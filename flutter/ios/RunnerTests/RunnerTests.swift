import Network
import XCTest

class RunnerTests: XCTestCase {
  func testBrowserSchemeDecisionAllowsWebSchemes() {
    for scheme in ["http", "https", "HTTP", "HTTPS", "about", "data", "blob", "javascript"] {
      XCTAssertEqual(
        BrowserNavigationPolicy.schemeDecision(forScheme: scheme),
        .allowInWebView,
        "Expected \(scheme) to load in WebView"
      )
    }
    XCTAssertEqual(
      BrowserNavigationPolicy.schemeDecision(forScheme: nil),
      .allowInWebView,
      "Expected nil scheme to let WebKit decide"
    )
  }

  func testBrowserSchemeDecisionOpensAllowlistedExternalSchemes() {
    for scheme in ["mailto", "tel", "sms", "MAILTO", "Tel", "SMS"] {
      XCTAssertEqual(
        BrowserNavigationPolicy.schemeDecision(forScheme: scheme),
        .openExternally,
        "Expected \(scheme) to open externally"
      )
    }
  }

  func testBrowserSchemeDecisionBlocksOtherSchemes() {
    for scheme in ["file", "facetime", "itms-apps", "intent", "custom", ""] {
      XCTAssertEqual(
        BrowserNavigationPolicy.schemeDecision(forScheme: scheme),
        .block,
        "Expected \(scheme) to be blocked"
      )
    }
  }

  func testJavaScriptDialogCompletionResolvesAtMostOnce() {
    var received: [Bool] = []
    var completion: JavaScriptDialogCompletion<Bool>? = JavaScriptDialogCompletion(
      defaultValue: false
    ) { value in
      received.append(value)
    }
    completion?.resolve(true)
    completion?.resolve(false)
    completion = nil
    XCTAssertEqual(received, [true])
  }

  func testJavaScriptDialogCompletionResolvesDefaultOnDeinit() {
    var received: [String?] = []
    var completion: JavaScriptDialogCompletion<String?>? = JavaScriptDialogCompletion(
      defaultValue: nil
    ) { value in
      received.append(value)
    }
    XCTAssertNotNil(completion)
    XCTAssertTrue(received.isEmpty)
    completion = nil
    XCTAssertEqual(received.count, 1)
    XCTAssertNil(received[0])
  }

  func testNetworkPathMonitorMakeSnapshotPreservesRawFieldsAndPrimaryInterface() {
    let satisfied = TunnNetworkPathMonitor.makeSnapshot(
      isSatisfied: true,
      interfaces: [
        (name: "en0", type: .wifi),
        (name: "pdp_ip0", type: .cellular),
      ],
      gateways: ["fe80::1%en0", "192.168.1.1"],
      isExpensive: false,
      isConstrained: true,
      isInitial: true
    )
    XCTAssertEqual(satisfied.status, .satisfied)
    XCTAssertTrue(satisfied.isInitial)
    XCTAssertEqual(satisfied.primaryInterface, "en0:wifi")
    XCTAssertEqual(satisfied.interfaces, ["en0:wifi", "pdp_ip0:cellular"])
    XCTAssertEqual(satisfied.gateways, ["fe80::1%en0", "192.168.1.1"])
    XCTAssertEqual(satisfied.isExpensive, false)
    XCTAssertEqual(satisfied.isConstrained, true)

    let unsatisfied = TunnNetworkPathMonitor.makeSnapshot(
      isSatisfied: false,
      interfaces: [(name: "en0", type: .wifi)],
      gateways: ["192.168.1.1"],
      isExpensive: true,
      isConstrained: true,
      isInitial: false
    )
    XCTAssertEqual(unsatisfied.status, .unsatisfied)
    XCTAssertFalse(unsatisfied.isInitial)
    XCTAssertNil(unsatisfied.primaryInterface)
    XCTAssertTrue(unsatisfied.interfaces.isEmpty)
    XCTAssertTrue(unsatisfied.gateways.isEmpty)
    XCTAssertNil(unsatisfied.isExpensive)
    XCTAssertNil(unsatisfied.isConstrained)
  }

  func testNetworkPathMonitorNextEmittableSnapshotMarksFirstInitialAndDedupsIdenticalRaw() {
    let monitor = TunnNetworkPathMonitor()
    let wifi = TunnNetworkPathMonitor.makeSnapshot(
      isSatisfied: true,
      interfaces: [(name: "en0", type: .wifi)],
      gateways: ["192.168.1.1"],
      isExpensive: false,
      isConstrained: false,
      isInitial: false
    )
    let cell = TunnNetworkPathMonitor.makeSnapshot(
      isSatisfied: true,
      interfaces: [(name: "pdp_ip0", type: .cellular)],
      gateways: ["10.0.0.1"],
      isExpensive: true,
      isConstrained: false,
      isInitial: false
    )

    let first = monitor.nextEmittableSnapshot(for: wifi)
    XCTAssertNotNil(first)
    XCTAssertEqual(first?.isInitial, true)
    XCTAssertEqual(first?.primaryInterface, "en0:wifi")

    XCTAssertNil(monitor.nextEmittableSnapshot(for: wifi))

    let second = monitor.nextEmittableSnapshot(for: cell)
    XCTAssertNotNil(second)
    XCTAssertEqual(second?.isInitial, false)
    XCTAssertEqual(second?.primaryInterface, "pdp_ip0:cellular")

    XCTAssertNil(monitor.nextEmittableSnapshot(for: cell))
  }

  func testNetworkPathMonitorGenerationInvalidatesStaleCallbacks() {
    let monitor = TunnNetworkPathMonitor()
    let gen1 = monitor.advanceGeneration()
    XCTAssertTrue(monitor.isCurrentGeneration(gen1))

    let gen2 = monitor.advanceGeneration()
    XCTAssertFalse(monitor.isCurrentGeneration(gen1))
    XCTAssertTrue(monitor.isCurrentGeneration(gen2))
  }

  func testPushBridgeClearDeliveredNotificationsFallsBackToAlertNode() {
    let fallbackUserInfo: [AnyHashable: Any] = [
      "tunn": [
        "id": "alert-1",
        "room": "room-1",
        "node": "workstation-a",
      ]
    ]
    XCTAssertTrue(
      TunnPushBridge.deliveredNotificationMatchesClearFilter(
        userInfo: fallbackUserInfo,
        threadIdentifier: "",
        node: "workstation-a",
        tab: nil
      )
    )
    XCTAssertFalse(
      TunnPushBridge.deliveredNotificationMatchesClearFilter(
        userInfo: fallbackUserInfo,
        threadIdentifier: "",
        node: "workstation-b",
        tab: nil
      )
    )
  }

  func testPushBridgeExtractTapPayloadFallsBackToAlertRoom() {
    let userInfo: [AnyHashable: Any] = [
      "tunn_target": [
        "node": "workstation-a",
        "tab": "pane-1",
        "id": "alert-1",
      ],
      "tunn": [
        "room": "room-fallback",
        "node": "workstation-a",
        "id": "alert-1",
      ],
    ]
    let payload = TunnPushBridge.extractTapPayload(from: userInfo)
    XCTAssertNotNil(payload)
    XCTAssertEqual(payload?.node, "workstation-a")
    XCTAssertEqual(payload?.tab, "pane-1")
    XCTAssertEqual(payload?.room, "room-fallback")
    XCTAssertEqual(payload?.id, "alert-1")
  }
}
