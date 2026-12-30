import Network
import XCTest

class RunnerTests: XCTestCase {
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
      isConstrained: true
    )
    XCTAssertEqual(satisfied.status, .satisfied)
    XCTAssertEqual(satisfied.primaryInterface, "en0:wifi")
    XCTAssertEqual(satisfied.interfaces, ["en0:wifi", "pdp_ip0:cellular"])
    XCTAssertEqual(satisfied.gateways, ["fe80::1%en0", "192.168.1.1"])
    XCTAssertEqual(satisfied.isExpensive, false)
    XCTAssertEqual(satisfied.isConstrained, true)
    XCTAssertNil(satisfied.interfacesSnapshot)

    let unsatisfied = TunnNetworkPathMonitor.makeSnapshot(
      isSatisfied: false,
      interfaces: [(name: "en0", type: .wifi)],
      gateways: ["192.168.1.1"],
      isExpensive: true,
      isConstrained: true
    )
    XCTAssertEqual(unsatisfied.status, .unsatisfied)
    XCTAssertNil(unsatisfied.primaryInterface)
    XCTAssertTrue(unsatisfied.interfaces.isEmpty)
    XCTAssertTrue(unsatisfied.gateways.isEmpty)
    XCTAssertNil(unsatisfied.isExpensive)
    XCTAssertNil(unsatisfied.isConstrained)
    XCTAssertNil(unsatisfied.interfacesSnapshot)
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

  func testPushBridgeExtractTapPayloadDecodesJSONStringTunnFallback() {
    let userInfo: [AnyHashable: Any] = [
      "tunn": #"{"room":"room-str","node":"workstation-a","id":"alert-str"}"#
    ]
    let payload = TunnPushBridge.extractTapPayload(from: userInfo)
    XCTAssertNotNil(payload)
    XCTAssertEqual(payload?.room, "room-str")
    XCTAssertEqual(payload?.node, "workstation-a")
    XCTAssertEqual(payload?.id, "alert-str")
    XCTAssertNil(payload?.tab)
    XCTAssertNil(payload?.state)
    XCTAssertNil(payload?.since)
    XCTAssertNil(payload?.snippet)
  }

  func testPushBridgeExtractTapPayloadDecodesJSONDataTunnFallback() {
    let data = Data(#"{"room":"room-data","node":"workstation-b","id":"alert-data"}"#.utf8)
    let userInfo: [AnyHashable: Any] = ["tunn": data]
    let payload = TunnPushBridge.extractTapPayload(from: userInfo)
    XCTAssertNotNil(payload)
    XCTAssertEqual(payload?.room, "room-data")
    XCTAssertEqual(payload?.node, "workstation-b")
    XCTAssertEqual(payload?.id, "alert-data")
    XCTAssertNil(payload?.tab)
    XCTAssertNil(payload?.state)
    XCTAssertNil(payload?.since)
    XCTAssertNil(payload?.snippet)
  }

  func testPushBridgeExtractTapPayloadRejectsMalformedOrNonDictionaryTunn() {
    let invalidPayloads: [Any] = [
      "{not-valid-json",
      #"["room-1","workstation-a"]"#,
      "42",
      "{}",
      Data("{bad".utf8),
      Data("[1,2,3]".utf8),
      123,
    ]
    for raw in invalidPayloads {
      XCTAssertNil(TunnPushBridge.extractTapPayload(from: ["tunn": raw]))
    }
  }

  func testPushPayloadDecodingAndAlertFieldExtractionAcrossDictStringAndData() {
    let envelopeDict: [String: Any] = [
      "v": 1,
      "room": "room-1",
      "node": "workstation-a",
      "id": "alert-1",
      "ct": "Y3Q=",
      "sig": "c2ln",
      "key": "a2V5",
    ]
    let envelopeJSON = #"{"v":1,"room":"room-1","node":"workstation-a","id":"alert-1","ct":"Y3Q=","sig":"c2ln","key":"a2V5"}"#
    let envelopeData = Data(envelopeJSON.utf8)

    for raw in [envelopeDict as Any, envelopeJSON, envelopeData] {
      let envelope = PushAlertEnvelope.from(userInfo: ["tunn": raw])
      XCTAssertEqual(envelope?.v, 1)
      XCTAssertEqual(envelope?.room, "room-1")
      XCTAssertEqual(envelope?.node, "workstation-a")
      XCTAssertEqual(envelope?.id, "alert-1")
      XCTAssertEqual(envelope?.keys, ["": "a2V5"])
      XCTAssertNil(PushAlertDismiss.from(userInfo: ["tunn": raw]))
      XCTAssertEqual(extractAlertID(from: ["tunn": raw]), "alert-1")
      XCTAssertEqual(extractAlertRoom(from: ["tunn": raw]), "room-1")
      XCTAssertEqual(extractAlertNode(from: ["tunn": raw]), "workstation-a")
    }

    let dismissDict: [String: Any] = [
      "v": 1,
      "action": "dismiss",
      "room": "room-2",
      "node": "workstation-b",
      "id": "alert-2",
      "sig": "c2ln",
    ]
    let dismissJSON = #"{"v":1,"action":"dismiss","room":"room-2","node":"workstation-b","id":"alert-2","sig":"c2ln"}"#
    let dismissData = Data(dismissJSON.utf8)

    for raw in [dismissDict as Any, dismissJSON, dismissData] {
      let dismiss = PushAlertDismiss.from(userInfo: ["tunn": raw])
      XCTAssertEqual(dismiss?.v, 1)
      XCTAssertEqual(dismiss?.action, "dismiss")
      XCTAssertEqual(dismiss?.room, "room-2")
      XCTAssertEqual(dismiss?.node, "workstation-b")
      XCTAssertEqual(dismiss?.id, "alert-2")
      XCTAssertNil(PushAlertEnvelope.from(userInfo: ["tunn": raw]))
    }

    // Wrong action must be rejected by PushAlertDismiss.
    let nonDismissJSON = #"{"v":1,"action":"noop","room":"room-2","node":"workstation-b","id":"alert-2","sig":"c2ln"}"#
    XCTAssertNil(PushAlertDismiss.from(userInfo: ["tunn": nonDismissJSON]))
    XCTAssertNil(PushAlertEnvelope.from(userInfo: ["tunn": "{invalid"]))
    XCTAssertNil(PushAlertDismiss.from(userInfo: ["tunn": Data("{invalid".utf8)]))

    // Verify "tunn" takes precedence over "tunn_target", with empty/missing falling back.
    let precedenceInfo: [AnyHashable: Any] = [
      "tunn": #"{"id":"from-tunn","room":"","node":"tunn-node"}"#,
      "tunn_target": [
        "id": "from-target",
        "room": "target-room",
        "node": "target-node",
      ],
    ]
    XCTAssertEqual(extractAlertID(from: precedenceInfo), "from-tunn")
    XCTAssertEqual(extractAlertRoom(from: precedenceInfo), "target-room")
    XCTAssertEqual(extractAlertNode(from: precedenceInfo), "tunn-node")
  }
}
