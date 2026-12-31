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

  func testInboxQueueMixedTimestampSortingAndPruning() throws {
    guard let group = PushKeychainStore.defaultAccessGroupForTesting() else {
      throw XCTSkip("no entitled keychain access group available in this environment")
    }
    PushKeychainStore.accessGroupResolver = { group }
    _ = PushInboxQueueStore.clear()
    defer { _ = PushInboxQueueStore.clear() }

    // Enqueue scrambled mix of malformed, non-fractional, and fractional timestamps,
    // including two distinct formats representing the exact same instant to verify
    // deterministic ID tie-breaking.
    let scrambled = [
      makeAlert(id: "t-1250", receivedAtRaw: "2026-12-06T12:00:01.250Z"),
      makeAlert(id: "t-1000-b", receivedAtRaw: "2026-12-06T12:00:01.000Z"),
      makeAlert(id: "bad-z", receivedAtRaw: ""),
      makeAlert(id: "t-0500", receivedAtRaw: "2026-12-06T12:00:00.500Z"),
      makeAlert(id: "t-1000-a", receivedAtRaw: "2026-12-06T12:00:01Z"),
      makeAlert(id: "bad-a", receivedAtRaw: "not-a-timestamp"),
    ]
    for alert in scrambled {
      XCTAssertEqual(PushInboxQueueStore.enqueue(alert, maxItems: 0), errSecSuccess)
    }

    let drained = PushInboxQueueStore.drainAll()
    XCTAssertEqual(
      drained.map { $0.id },
      ["bad-a", "bad-z", "t-0500", "t-1000-a", "t-1000-b", "t-1250"]
    )

    // Verify pruneExcess drops malformed (.distantPast) and oldest valid items first,
    // using account tie-breaking on equal timestamps.
    for alert in scrambled {
      XCTAssertEqual(PushInboxQueueStore.enqueue(alert, maxItems: 0), errSecSuccess)
    }
    // Enqueue a newer item with maxItems: 3 -> retains t-1000-b, t-1250, t-2000.
    let newest = makeAlert(id: "t-2000", receivedAtRaw: "2026-12-06T12:00:02Z")
    XCTAssertEqual(PushInboxQueueStore.enqueue(newest, maxItems: 3), errSecSuccess)
    let pruned = PushInboxQueueStore.drainAll()
    XCTAssertEqual(pruned.map { $0.id }, ["t-1000-b", "t-1250", "t-2000"])
  }

  func testTimestampFormatAndParseThreadSafety() {
    let baseDate = Date(timeIntervalSince1970: 1_700_000_001.250)
    let formatted = DeliveredPushAlert.formatTimestamp(baseDate)
    XCTAssertEqual(formatted, "2023-11-14T22:13:21.250Z")
    XCTAssertEqual(DeliveredPushAlert.parseTimestamp(formatted), baseDate)
    XCTAssertEqual(
      DeliveredPushAlert.parseTimestamp("2023-11-14T22:13:21Z"),
      Date(timeIntervalSince1970: 1_700_000_001)
    )
    XCTAssertNil(DeliveredPushAlert.parseTimestamp("not-a-timestamp"))
    XCTAssertNil(DeliveredPushAlert.parseTimestamp(""))

    let lock = NSLock()
    var mismatches = 0
    DispatchQueue.concurrentPerform(iterations: 64) { i in
      let date = Date(timeIntervalSince1970: 1_700_000_000 + Double(i) * 0.125)
      let text = DeliveredPushAlert.formatTimestamp(date)
      let parsed = DeliveredPushAlert.parseTimestamp(text)
      let plainParsed = DeliveredPushAlert.parseTimestamp("2026-12-06T12:00:01Z")
      if parsed != date || plainParsed == nil {
        lock.lock()
        mismatches += 1
        lock.unlock()
      }
    }
    XCTAssertEqual(mismatches, 0)
  }

  private func makeAlert(
    id: String,
    snippet: String = "",
    receivedAt: Date
  ) -> DeliveredPushAlert {
    makeAlert(
      id: id,
      snippet: snippet,
      receivedAtRaw: DeliveredPushAlert.formatTimestamp(receivedAt)
    )
  }

  private func makeAlert(
    id: String,
    snippet: String = "",
    receivedAtRaw: String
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
      receivedAt: receivedAtRaw
    )
  }
}
