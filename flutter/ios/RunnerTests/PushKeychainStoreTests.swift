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
}
