import Foundation
import Security
import XCTest

/// Exercises `PushKeychainStore`'s access-group handling directly (the type is
/// compiled into the test target). The closed-failure case is the one whose
/// shipped symptom is "notifications silently never arrive": when the shared
/// access group cannot be resolved the store must never fall back to the
/// process default access group — it must fail closed.
final class PushKeychainStoreTests: XCTestCase {
  private var savedResolver: (() -> String?)!

  override func setUp() {
    super.setUp()
    savedResolver = PushKeychainStore.accessGroupResolver
    PushKeychainStore.resetCacheForTesting()
  }

  override func tearDown() {
    PushKeychainStore.accessGroupResolver = savedResolver
    PushKeychainStore.resetCacheForTesting()
    super.tearDown()
  }

  func testUnresolvedSharedGroupFailsClosed() {
    PushKeychainStore.accessGroupResolver = { nil }

    XCTAssertEqual(
      PushKeychainStore.writeData(Data("secret".utf8)), errSecMissingEntitlement,
      "write must fail closed when the shared access group cannot be resolved")
    XCTAssertNil(
      PushKeychainStore.readData(),
      "read must fail closed when the shared access group cannot be resolved")
    XCTAssertEqual(
      PushKeychainStore.clear(), errSecMissingEntitlement,
      "clear must fail closed when the shared access group cannot be resolved")
  }

  func testResolvedGroupRoundTrips() throws {
    guard let group = PushKeychainStore.defaultAccessGroupForTesting() else {
      throw XCTSkip("no entitled keychain access group available in this environment")
    }
    PushKeychainStore.accessGroupResolver = { group }

    let payload = Data("{\"room_id\":\"r1\"}".utf8)
    XCTAssertEqual(PushKeychainStore.writeData(payload), errSecSuccess)
    defer { PushKeychainStore.clear() }
    XCTAssertEqual(PushKeychainStore.readData(), payload)
    XCTAssertEqual(PushKeychainStore.clear(), errSecSuccess)
    XCTAssertNil(PushKeychainStore.readData())
  }

  func testInboxQueueFailsClosedWhenUnresolved() {
    PushKeychainStore.accessGroupResolver = { nil }
    let alert = makeAlert(id: "env-1", receivedAt: Date(timeIntervalSince1970: 1_700_000_000))

    XCTAssertEqual(PushInboxQueueStore.enqueue(alert), errSecMissingEntitlement)
    XCTAssertEqual(PushInboxQueueStore.remove(id: "env-1"), errSecMissingEntitlement)
    XCTAssertTrue(PushInboxQueueStore.drainAll().isEmpty)
    XCTAssertEqual(PushInboxQueueStore.clear(), errSecMissingEntitlement)
  }

  func testInboxQueueRemoveSpecificAlert() throws {
    guard let group = PushKeychainStore.defaultAccessGroupForTesting() else {
      throw XCTSkip("no entitled keychain access group available in this environment")
    }
    PushKeychainStore.accessGroupResolver = { group }
    _ = PushInboxQueueStore.clear()
    defer { _ = PushInboxQueueStore.clear() }

    XCTAssertEqual(PushInboxQueueStore.remove(id: ""), errSecParam)

    let t1 = Date(timeIntervalSince1970: 1_700_000_001)
    let t2 = Date(timeIntervalSince1970: 1_700_000_002)
    XCTAssertEqual(PushInboxQueueStore.enqueue(makeAlert(id: "env-1", receivedAt: t1)), errSecSuccess)
    XCTAssertEqual(PushInboxQueueStore.enqueue(makeAlert(id: "env-2", receivedAt: t2)), errSecSuccess)

    // Cross-node or cross-room scoped remove must leave the item untouched.
    XCTAssertEqual(
      PushInboxQueueStore.remove(id: "env-1", node: "workstation-b", room: "room-1"),
      errSecSuccess
    )
    XCTAssertEqual(
      PushInboxQueueStore.remove(id: "env-1", node: "workstation-a", room: "room-other"),
      errSecSuccess
    )
    // Matching node+room scoped remove deletes env-1.
    XCTAssertEqual(
      PushInboxQueueStore.remove(id: "env-1", node: "workstation-a", room: "room-1"),
      errSecSuccess
    )
    XCTAssertEqual(PushInboxQueueStore.remove(id: "env-missing"), errSecSuccess)

    let drained = PushInboxQueueStore.drainAll()
    XCTAssertEqual(drained.map { $0.id }, ["env-2"])
  }

  func testDismissedQueueFailsClosedWhenUnresolved() {
    PushKeychainStore.accessGroupResolver = { nil }
    let record = DismissedPushAlert(
      id: "env-1",
      room: "room-1",
      node: "workstation-a",
      dismissedAt: DeliveredPushAlert.formatTimestamp(Date(timeIntervalSince1970: 1_700_000_000))
    )
    XCTAssertEqual(PushDismissedQueueStore.enqueue(record), errSecMissingEntitlement)
    XCTAssertFalse(PushDismissedQueueStore.contains(id: "env-1"))
    XCTAssertEqual(PushDismissedQueueStore.remove(id: "env-1"), errSecMissingEntitlement)
    XCTAssertTrue(PushDismissedQueueStore.drainAll().isEmpty)
    XCTAssertEqual(PushDismissedQueueStore.clear(), errSecMissingEntitlement)
  }

  func testDismissedQueueEnqueueContainsDrainCapAndClear() throws {
    guard let group = PushKeychainStore.defaultAccessGroupForTesting() else {
      throw XCTSkip("no entitled keychain access group available in this environment")
    }
    PushKeychainStore.accessGroupResolver = { group }
    _ = PushDismissedQueueStore.clear()
    defer { _ = PushDismissedQueueStore.clear() }

    let d1 = DismissedPushAlert(
      id: "env-1",
      room: "room-1",
      node: "workstation-a",
      dismissedAt: DeliveredPushAlert.formatTimestamp(Date(timeIntervalSince1970: 1_700_000_001))
    )
    let d2 = DismissedPushAlert(
      id: "env-2",
      room: "room-1",
      node: "workstation-a",
      dismissedAt: DeliveredPushAlert.formatTimestamp(Date(timeIntervalSince1970: 1_700_000_002))
    )
    let d3 = DismissedPushAlert(
      id: "env-3",
      room: "room-1",
      node: "workstation-a",
      dismissedAt: DeliveredPushAlert.formatTimestamp(Date(timeIntervalSince1970: 1_700_000_003))
    )

    XCTAssertEqual(PushDismissedQueueStore.enqueue(d1, maxItems: 2), errSecSuccess)
    XCTAssertTrue(PushDismissedQueueStore.contains(id: "env-1"))
    XCTAssertTrue(PushDismissedQueueStore.contains(id: "env-1", node: "workstation-a", room: "room-1"))
    XCTAssertFalse(PushDismissedQueueStore.contains(id: "env-1", node: "workstation-b", room: "room-1"))
    XCTAssertFalse(PushDismissedQueueStore.contains(id: "env-1", node: "workstation-a", room: "room-other"))
    // Cross-node remove leaves d1 intact.
    XCTAssertEqual(PushDismissedQueueStore.remove(id: "env-1", node: "workstation-b", room: "room-1"), errSecSuccess)
    XCTAssertTrue(PushDismissedQueueStore.contains(id: "env-1", node: "workstation-a", room: "room-1"))
    XCTAssertEqual(PushDismissedQueueStore.enqueue(d2, maxItems: 2), errSecSuccess)
    XCTAssertEqual(PushDismissedQueueStore.enqueue(d3, maxItems: 2), errSecSuccess)

    // Cap of 2 prunes oldest (env-1).
    XCTAssertFalse(PushDismissedQueueStore.contains(id: "env-1"))
    XCTAssertTrue(PushDismissedQueueStore.contains(id: "env-2"))
    XCTAssertTrue(PushDismissedQueueStore.contains(id: "env-3"))

    let drained = PushDismissedQueueStore.drainAll()
    XCTAssertEqual(drained.map { $0.id }, ["env-2", "env-3"])
    XCTAssertFalse(PushDismissedQueueStore.contains(id: "env-2"))
    XCTAssertTrue(PushDismissedQueueStore.drainAll().isEmpty)

    XCTAssertEqual(PushDismissedQueueStore.enqueue(d1), errSecSuccess)
    XCTAssertEqual(PushDismissedQueueStore.enqueue(d2), errSecSuccess)
    XCTAssertEqual(PushDismissedQueueStore.remove(id: ""), errSecParam)
    XCTAssertEqual(PushDismissedQueueStore.remove(id: "env-1"), errSecSuccess)
    XCTAssertEqual(PushDismissedQueueStore.remove(id: "env-missing"), errSecSuccess)
    XCTAssertFalse(PushDismissedQueueStore.contains(id: "env-1"))
    XCTAssertTrue(PushDismissedQueueStore.contains(id: "env-2"))
    XCTAssertEqual(PushDismissedQueueStore.clear(), errSecSuccess)
    XCTAssertFalse(PushDismissedQueueStore.contains(id: "env-2"))
  }

  func testInboxQueueEnqueueDrainAndCap() throws {
    guard let group = PushKeychainStore.defaultAccessGroupForTesting() else {
      throw XCTSkip("no entitled keychain access group available in this environment")
    }
    PushKeychainStore.accessGroupResolver = { group }
    _ = PushInboxQueueStore.clear()
    defer { _ = PushInboxQueueStore.clear() }

    let t1 = Date(timeIntervalSince1970: 1_700_000_001)
    let t2 = Date(timeIntervalSince1970: 1_700_000_002)
    let t3 = Date(timeIntervalSince1970: 1_700_000_003)

    let a1 = makeAlert(id: "env-1", receivedAt: t1)
    let a2 = makeAlert(id: "env-2", receivedAt: t2)
    let a3 = makeAlert(id: "env-3", receivedAt: t3)

    XCTAssertEqual(PushInboxQueueStore.enqueue(a1, maxItems: 2), errSecSuccess)
    XCTAssertEqual(PushInboxQueueStore.enqueue(a2, maxItems: 2), errSecSuccess)
    XCTAssertEqual(PushInboxQueueStore.enqueue(a3, maxItems: 2), errSecSuccess)

    // Cap of 2 should have pruned oldest (env-1).
    let drained = PushInboxQueueStore.drainAll()
    XCTAssertEqual(drained.map { $0.id }, ["env-2", "env-3"])

    // Second drain is empty.
    XCTAssertTrue(PushInboxQueueStore.drainAll().isEmpty)
  }

  func testDeliveredPushAlertSnippetPersistenceRoundTrip() throws {
    let snippet = "Bash: git push --force origin feat/auth\n❯ 1. Yes\n2. No"
    let alert = makeAlert(
      id: "env-snip",
      snippet: snippet,
      receivedAt: Date(timeIntervalSince1970: 1_700_000_010)
    )
    let encoded = try JSONEncoder().encode(alert)
    let decoded = try JSONDecoder().decode(DeliveredPushAlert.self, from: encoded)
    XCTAssertEqual(decoded, alert)
    XCTAssertEqual(decoded.snippet, snippet)

    // Decoding a persisted entry from before `snippet` existed defaults to "".
    var legacyDict = try XCTUnwrap(
      try JSONSerialization.jsonObject(with: encoded) as? [String: Any]
    )
    XCTAssertEqual(legacyDict["snippet"] as? String, snippet)
    legacyDict.removeValue(forKey: "snippet")
    let legacyData = try JSONSerialization.data(withJSONObject: legacyDict)
    let legacyDecoded = try JSONDecoder().decode(DeliveredPushAlert.self, from: legacyData)
    XCTAssertEqual(legacyDecoded.snippet, "")
  }

  private func makeAlert(
    id: String,
    snippet: String = "",
    receivedAt: Date
  ) -> DeliveredPushAlert {
    DeliveredPushAlert(
      id: id,
      room: "room-1",
      node: "workstation-a",
      tab: "tab-1",
      state: "blocked",
      kind: "permission",
      title: "Fix tests",
      app: "claude",
      workspace: "ws-1",
      workspaceLabel: "main",
      cwd: "~/Projects/repo",
      cwdLabel: "repo",
      msg: "Approve tool call",
      snippet: snippet,
      since: "2026-12-06T12:00:00Z",
      receivedAt: DeliveredPushAlert.formatTimestamp(receivedAt)
    )
  }
}
