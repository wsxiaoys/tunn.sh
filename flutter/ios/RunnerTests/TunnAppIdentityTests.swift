import Foundation
import Security
import XCTest

final class TunnAppIdentityTests: XCTestCase {
  private var savedResolver: (() -> String?)!

  override func setUp() {
    super.setUp()
    savedResolver = TunnSharedKeychain.accessGroupResolver
    TunnSharedKeychain.resetCacheForTesting()
  }

  override func tearDown() {
    TunnSharedKeychain.accessGroupResolver = savedResolver
    TunnSharedKeychain.resetCacheForTesting()
    super.tearDown()
  }

  func testHostBundleIdentifierStripsAllExtensionSuffixesAndDefaultsToCanonicalID() {
    XCTAssertEqual(TunnAppIdentity.defaultHostBundleIdentifier, "sh.tunn.ios-app")
    XCTAssertEqual(
      TunnAppIdentity.hostBundleIdentifier(forBundleIdentifier: nil),
      "sh.tunn.ios-app"
    )
    XCTAssertEqual(
      TunnAppIdentity.hostBundleIdentifier(forBundleIdentifier: ""),
      "sh.tunn.ios-app"
    )
    XCTAssertEqual(
      TunnAppIdentity.hostBundleIdentifier(forBundleIdentifier: "sh.tunn.ios-app"),
      "sh.tunn.ios-app"
    )
    XCTAssertEqual(
      TunnAppIdentity.hostBundleIdentifier(forBundleIdentifier: "sh.tunn.ios-app.PacketTunnel"),
      "sh.tunn.ios-app"
    )
    XCTAssertEqual(
      TunnAppIdentity.hostBundleIdentifier(forBundleIdentifier: "sh.tunn.ios-app.ShareExtension"),
      "sh.tunn.ios-app"
    )
    XCTAssertEqual(
      TunnAppIdentity.hostBundleIdentifier(forBundleIdentifier: "sh.tunn.ios-app.NotificationService"),
      "sh.tunn.ios-app"
    )
    XCTAssertEqual(
      TunnAppIdentity.hostBundleIdentifier(forBundleIdentifier: "sh.tunn.ios-app.LiveActivity"),
      "sh.tunn.ios-app"
    )
    XCTAssertEqual(
      TunnAppIdentity.appGroupID(forBundleIdentifier: nil),
      "group.sh.tunn.ios-app"
    )
    XCTAssertEqual(
      TunnAppIdentity.appGroupID(forBundleIdentifier: "com.example.tunn.NotificationService"),
      "group.com.example.tunn"
    )
  }

  func testSharedAccessGroupCompositionStripsExtensionSuffixesAndFailsClosed() {
    XCTAssertEqual(
      TunnSharedKeychain.sharedAccessGroup(
        forBundleIdentifier: "sh.tunn.ios-app",
        appIdentifierPrefix: "ABCDE12345."
      ),
      "ABCDE12345.sh.tunn.ios-app.shared"
    )
    XCTAssertEqual(
      TunnSharedKeychain.sharedAccessGroup(
        forBundleIdentifier: "sh.tunn.ios-app.NotificationService",
        appIdentifierPrefix: "ABCDE12345."
      ),
      "ABCDE12345.sh.tunn.ios-app.shared"
    )
    XCTAssertEqual(
      TunnSharedKeychain.sharedAccessGroup(
        forBundleIdentifier: "sh.tunn.ios-app.PacketTunnel",
        appIdentifierPrefix: "ABCDE12345."
      ),
      "ABCDE12345.sh.tunn.ios-app.shared"
    )
    XCTAssertEqual(
      TunnSharedKeychain.sharedAccessGroup(
        forBundleIdentifier: "sh.tunn.ios-app.ShareExtension",
        appIdentifierPrefix: "ABCDE12345."
      ),
      "ABCDE12345.sh.tunn.ios-app.shared"
    )
    XCTAssertNil(
      TunnSharedKeychain.sharedAccessGroup(
        forBundleIdentifier: nil,
        appIdentifierPrefix: "ABCDE12345."
      )
    )
    XCTAssertNil(
      TunnSharedKeychain.sharedAccessGroup(
        forBundleIdentifier: "",
        appIdentifierPrefix: "ABCDE12345."
      )
    )
    XCTAssertNil(
      TunnSharedKeychain.sharedAccessGroup(
        forBundleIdentifier: "sh.tunn.ios-app",
        appIdentifierPrefix: nil
      )
    )
    XCTAssertNil(
      TunnSharedKeychain.sharedAccessGroup(
        forBundleIdentifier: "sh.tunn.ios-app",
        appIdentifierPrefix: ""
      )
    )
  }

  func testSharedKeychainCachesOnlySuccessfulResolutionAcrossBothStores() {
    var calls = 0
    TunnSharedKeychain.accessGroupResolver = {
      calls += 1
      return calls == 1 ? nil : "TEAM.sh.tunn.ios-app.shared"
    }

    // Transient nil is not cached; next call retries and succeeds.
    XCTAssertNil(PushKeychainStore.sharedAccessGroup())
    XCTAssertEqual(TunnVpnKeychainStore.sharedAccessGroup(), "TEAM.sh.tunn.ios-app.shared")
    XCTAssertEqual(PushKeychainStore.sharedAccessGroup(), "TEAM.sh.tunn.ios-app.shared")
    XCTAssertEqual(calls, 2)

    // Resetting cache via either store clears the single shared cache.
    TunnVpnKeychainStore.resetCacheForTesting()
    XCTAssertEqual(PushKeychainStore.sharedAccessGroup(), "TEAM.sh.tunn.ios-app.shared")
    XCTAssertEqual(calls, 3)
  }

  func testDefaultAccessGroupProbeWorksForBothStores() throws {
    guard let pushGroup = PushKeychainStore.defaultAccessGroupForTesting(),
          let vpnGroup = TunnVpnKeychainStore.defaultAccessGroupForTesting()
    else {
      throw XCTSkip("no entitled keychain access group available in this environment")
    }
    XCTAssertFalse(pushGroup.isEmpty)
    XCTAssertEqual(pushGroup, vpnGroup)
  }
}
