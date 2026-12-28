import Foundation
import XCTest

final class AlertEnvelopeTests: XCTestCase {
  private struct EnvelopeVectors: Decodable {
    let version: Int
    let identities: Identities
    let alertEnvelope: AlertEnvelopeSection
    let alertDismiss: AlertDismissSection
  }

  private struct Identities: Decodable {
    let host: HostIdentity
    let recipient: RecipientIdentity
    let otherRecipient: RecipientIdentity
  }

  private struct HostIdentity: Decodable {
    let seed: String
    let ed25519Pub: String
    let sshPub: String
  }

  private struct RecipientIdentity: Decodable {
    let seed: String
    let ed25519Pub: String
    let sshPub: String
    let fingerprint: String
    let x25519PrivUnclamped: String
    let x25519Pub: String
  }

  private struct AlertEnvelopeSection: Decodable {
    let domainPrefix: String
    let dekInfo: String
    let valid: [ValidAlertVector]
    let invalid: [InvalidAlertVector]
  }

  private struct ExpectedPresentation: Decodable {
    let title: String
    let subtitle: String
    let body: String
    let threadId: String
  }

  /// Mirrors `PushAlertAgent` with camelCase properties so `JSONDecoder.keyDecodingStrategy = .convertFromSnakeCase`
  /// works cleanly without clashing with `PushAlertAgent`'s explicit snake_case `CodingKeys`.
  private struct VectorAgent: Decodable {
    let tab: String
    let title: String?
    let app: String?
    let workspace: String?
    let workspaceLabel: String?
    let cwd: String?
    let cwdLabel: String?
    let state: String
    let kind: String?
    let msg: String?
    let since: String?

    var pushAlertAgent: PushAlertAgent {
      PushAlertAgent(
        tab: tab,
        title: title,
        app: app,
        workspace: workspace,
        workspaceLabel: workspaceLabel,
        cwd: cwd,
        cwdLabel: cwdLabel,
        state: state,
        kind: kind,
        msg: msg,
        since: since
      )
    }
  }

  private struct ValidAlertVector: Decodable {
    let name: String
    let roomId: String
    let nodeName: String
    let id: String
    let plaintext: String
    let ct: String
    let sig: String
    let keys: [String: String]
    let expectedAgent: VectorAgent
    let expectedSnippet: String?
    let expectedPresentation: ExpectedPresentation
  }

  private struct InvalidAlertVector: Decodable {
    let name: String
    let reason: String
    let roomId: String
    let nodeName: String
    let id: String
    let ct: String
    let sig: String
    let keys: [String: String]
  }

  private struct AlertDismissSection: Decodable {
    let domainPrefix: String
    let valid: [ValidDismissVector]
    let invalid: [InvalidDismissVector]
  }

  private struct ValidDismissVector: Decodable {
    let name: String
    let roomId: String
    let nodeName: String
    let id: String
    let sig: String
  }

  private struct InvalidDismissVector: Decodable {
    let name: String
    let reason: String
    let roomId: String
    let nodeName: String
    let id: String
    let sig: String
  }

  private struct BehaviorVectors: Decodable {
    let version: Int
    let dismissMatching: [DismissMatchingCase]
    let roomReconcile: [RoomReconcileCase]
    let alertPresentation: [AlertPresentationCase]
    let liveSummary: [LiveSummaryCase]
  }

  private struct DismissMatchingTarget: Decodable {
    let id: String
    let room: String
    let node: String
  }

  private struct DismissMatchingCase: Decodable {
    let name: String
    let notifId: String?
    let notifRoom: String?
    let notifNode: String?
    let dismiss: DismissMatchingTarget
    let expected: Bool
  }

  private struct RoomReconcileCase: Decodable {
    let name: String
    let notifId: String?
    let notifRoom: String?
    let notifNode: String?
    let roomId: String
    let onlineNodes: [String]
    let activeAlertIds: [String]
    let expected: Bool
  }

  private struct ExpectedAlertPresentationBehavior: Decodable {
    let title: String
    let subtitle: String
    let body: String
    let threadId: String
    let snippet: String?
    let target: [String: String]
  }

  private struct AlertPresentationCase: Decodable {
    let name: String
    let node: String
    let id: String
    let agent: VectorAgent
    let snippet: String?
    let expected: ExpectedAlertPresentationBehavior
  }

  private struct LiveSummaryCase: Decodable {
    let name: String
    let working: Int
    let blocked: Int
    let error: Int
    let done: Int
    let expectedTitle: String
    let expectedSubtitle: String
    let expectedOngoing: Bool
    let expectedUrgency: String
  }

  private func repoRootURL() -> URL {
    let testFileURL = URL(fileURLWithPath: #filePath)
    return testFileURL
      .deletingLastPathComponent() // RunnerTests
      .deletingLastPathComponent() // ios
      .deletingLastPathComponent() // flutter
      .deletingLastPathComponent() // repo root
  }

  private func snakeCaseDecoder() -> JSONDecoder {
    let decoder = JSONDecoder()
    decoder.keyDecodingStrategy = .convertFromSnakeCase
    return decoder
  }

  private func loadVectors() throws -> EnvelopeVectors {
    let fixtureURL = repoRootURL().appendingPathComponent("testdata/envelopes/vectors.json")
    let data = try Data(contentsOf: fixtureURL)
    return try snakeCaseDecoder().decode(EnvelopeVectors.self, from: data)
  }

  private func loadBehaviorVectors() throws -> BehaviorVectors {
    let fixtureURL = repoRootURL().appendingPathComponent("testdata/envelopes/behavior_vectors.json")
    let data = try Data(contentsOf: fixtureURL)
    return try snakeCaseDecoder().decode(BehaviorVectors.self, from: data)
  }

  private func makeKeychain(from vectors: EnvelopeVectors) -> SharedPushKeychain {
    let firstValid = vectors.alertEnvelope.valid[0]
    return SharedPushKeychain(
      x25519Priv: vectors.identities.recipient.x25519PrivUnclamped,
      roomID: firstValid.roomId,
      nodes: [firstValid.nodeName: vectors.identities.host.ed25519Pub]
    )
  }

  /// Verifies valid alert vectors across multi-key (`keys`) and APNs single-key
  /// (`v: 1`, singular `key`) wire formats.
  func testValidAlertVectorsOpenAndRoundTripUserInfo() throws {
    let vectors = try loadVectors()
    let keychain = makeKeychain(from: vectors)
    let recipientFP = vectors.identities.recipient.fingerprint
    XCTAssertGreaterThanOrEqual(vectors.alertEnvelope.valid.count, 5)

    for vec in vectors.alertEnvelope.valid {
      let expectedAgent = vec.expectedAgent.pushAlertAgent
      let envelope = PushAlertEnvelope(
        room: vec.roomId,
        node: vec.nodeName,
        id: vec.id,
        ct: vec.ct,
        sig: vec.sig,
        keys: vec.keys
      )

      // Multi-key dictionary and Data userInfo round-trip.
      let dictPayload: [String: Any] = [
        "room": vec.roomId,
        "node": vec.nodeName,
        "id": vec.id,
        "ct": vec.ct,
        "sig": vec.sig,
        "keys": vec.keys,
      ]
      XCTAssertEqual(
        PushAlertEnvelope.from(userInfo: ["tunn": dictPayload]),
        envelope,
        "from(userInfo: dict) failed for \(vec.name)"
      )
      let jsonData = try JSONEncoder().encode(envelope)
      XCTAssertEqual(
        PushAlertEnvelope.from(userInfo: ["tunn": jsonData]),
        envelope,
        "from(userInfo: data) failed for \(vec.name)"
      )

      let presentation = openAlert(envelope: envelope, keychain: keychain)
      XCTAssertNotNil(presentation, "openAlert returned nil for valid vector \(vec.name)")
      guard let presentation = presentation else { continue }

      XCTAssertEqual(presentation.title, vec.expectedPresentation.title, vec.name)
      XCTAssertEqual(presentation.subtitle, vec.expectedPresentation.subtitle, vec.name)
      XCTAssertEqual(presentation.body, vec.expectedPresentation.body, vec.name)
      XCTAssertEqual(presentation.threadIdentifier, vec.expectedPresentation.threadId, vec.name)

      XCTAssertEqual(presentation.target["id"], vec.id, vec.name)
      XCTAssertEqual(presentation.target["node"], vec.nodeName, vec.name)
      XCTAssertEqual(presentation.target["tab"], expectedAgent.tab, vec.name)
      XCTAssertEqual(presentation.target["state"], expectedAgent.state, vec.name)
      XCTAssertEqual(presentation.target["since"], expectedAgent.since ?? "", vec.name)
      XCTAssertEqual(presentation.target["snippet"], vec.expectedSnippet, vec.name)
      XCTAssertEqual(presentation.snippet, vec.expectedSnippet, vec.name)
      XCTAssertEqual(presentation.agent, expectedAgent, vec.name)

      // APNs single-key wire format (`internal/push/apns.go`): dict, Data, String, Codable.
      guard let recipientKey = vec.keys[recipientFP] else {
        XCTFail("vector \(vec.name) missing recipient key \(recipientFP)")
        continue
      }
      let apnsTunnDict: [String: Any] = [
        "v": 1,
        "id": vec.id,
        "room": vec.roomId,
        "node": vec.nodeName,
        "ct": vec.ct,
        "sig": vec.sig,
        "key": recipientKey,
      ]
      let expectedSingleKey = PushAlertEnvelope(
        v: 1,
        room: vec.roomId,
        node: vec.nodeName,
        id: vec.id,
        ct: vec.ct,
        sig: vec.sig,
        key: recipientKey
      )
      let fromApnsDict = PushAlertEnvelope.from(userInfo: ["tunn": apnsTunnDict])
      XCTAssertEqual(fromApnsDict, expectedSingleKey, "APNs dict decode failed for \(vec.name)")

      let rawJSON = try JSONSerialization.data(withJSONObject: apnsTunnDict)
      XCTAssertEqual(PushAlertEnvelope.from(userInfo: ["tunn": rawJSON]), expectedSingleKey, vec.name)
      let jsonStr = String(decoding: rawJSON, as: UTF8.self)
      XCTAssertEqual(PushAlertEnvelope.from(userInfo: ["tunn": jsonStr]), expectedSingleKey, vec.name)
      let encoded = try JSONEncoder().encode(expectedSingleKey)
      XCTAssertEqual(PushAlertEnvelope.from(userInfo: ["tunn": encoded]), expectedSingleKey, vec.name)

      if let singleKeyEnv = fromApnsDict {
        XCTAssertEqual(openAlert(envelope: singleKeyEnv, keychain: keychain), presentation, vec.name)
      }
    }
  }

  /// Edge cases on APNs singular `"key"` and version `"v"` wire fields.
  func testAPNsSingleKeyWireFormatEdgeCases() throws {
    let vectors = try loadVectors()
    let keychain = makeKeychain(from: vectors)
    let recipientFP = vectors.identities.recipient.fingerprint
    let otherFP = vectors.identities.otherRecipient.fingerprint
    let first = vectors.alertEnvelope.valid[0]
    let validKey = try XCTUnwrap(first.keys[recipientFP])

    func baseTunn(_ overrides: [String: Any] = [:]) -> [String: Any] {
      var dict: [String: Any] = [
        "v": 1,
        "id": first.id,
        "room": first.roomId,
        "node": first.nodeName,
        "ct": first.ct,
        "sig": first.sig,
        "key": validKey,
      ]
      for (k, v) in overrides { dict[k] = v }
      return dict
    }

    // Missing both "key" and "keys" fails decoding.
    var missingKey = baseTunn()
    missingKey.removeValue(forKey: "key")
    XCTAssertNil(PushAlertEnvelope.from(userInfo: ["tunn": missingKey]))

    // Non-string "key" fails decoding.
    XCTAssertNil(PushAlertEnvelope.from(userInfo: ["tunn": baseTunn(["key": 123])]))

    // Empty "key" decodes with empty keys and is rejected by openAlert.
    let emptyKeyEnv = try XCTUnwrap(PushAlertEnvelope.from(userInfo: ["tunn": baseTunn(["key": ""])]))
    XCTAssertTrue(emptyKeyEnv.keys.isEmpty)
    XCTAssertNil(openAlert(envelope: emptyKeyEnv, keychain: keychain))

    // Unsupported integer versions (v == 0, v == 2) are rejected by openAlert.
    for badV in [0, 2] {
      let badVEnv = try XCTUnwrap(PushAlertEnvelope.from(userInfo: ["tunn": baseTunn(["v": badV])]))
      XCTAssertEqual(badVEnv.v, badV)
      XCTAssertNil(openAlert(envelope: badVEnv, keychain: keychain))
    }

    // Non-integer "v" values (string, bool, fractional float) fail decoding.
    for invalidV in ["1", true, 1.5] as [Any] {
      XCTAssertNil(PushAlertEnvelope.from(userInfo: ["tunn": baseTunn(["v": invalidV])]))
    }

    // Another recipient's singular "key" cannot unwrap the DEK.
    let wrongRecipVec = try XCTUnwrap(
      vectors.alertEnvelope.invalid.first(where: { $0.name == "wrong_recipient" })
    )
    let otherKey = try XCTUnwrap(wrongRecipVec.keys[otherFP])
    let wrongRecipEnv = try XCTUnwrap(PushAlertEnvelope.from(userInfo: [
      "tunn": [
        "v": 1,
        "id": wrongRecipVec.id,
        "room": wrongRecipVec.roomId,
        "node": wrongRecipVec.nodeName,
        "ct": wrongRecipVec.ct,
        "sig": wrongRecipVec.sig,
        "key": otherKey,
      ] as [String: Any],
    ]))
    XCTAssertNil(openAlert(envelope: wrongRecipEnv, keychain: keychain))

    // Explicit null "keys" falls through to singular "key".
    let nullKeysEnv = try XCTUnwrap(PushAlertEnvelope.from(userInfo: ["tunn": baseTunn(["keys": NSNull()])]))
    XCTAssertNotNil(openAlert(envelope: nullKeysEnv, keychain: keychain))
  }

  func testInvalidAlertVectorsRejected() throws {
    let vectors = try loadVectors()
    let keychain = makeKeychain(from: vectors)
    XCTAssertEqual(vectors.alertEnvelope.invalid.count, 9)

    for vec in vectors.alertEnvelope.invalid {
      let envelope = PushAlertEnvelope(
        room: vec.roomId,
        node: vec.nodeName,
        id: vec.id,
        ct: vec.ct,
        sig: vec.sig,
        keys: vec.keys
      )
      XCTAssertNil(
        openAlert(envelope: envelope, keychain: keychain),
        "invalid vector \(vec.name) (\(vec.reason)) unexpectedly opened"
      )
    }
  }

  func testValidAndInvalidAlertDismissGoldenVectors() throws {
    let vectors = try loadVectors()
    let keychain = makeKeychain(from: vectors)
    XCTAssertEqual(vectors.alertDismiss.domainPrefix, "tunn-alert-dismiss-v1:")
    XCTAssertEqual(vectors.alertDismiss.valid.count, vectors.alertEnvelope.valid.count)
    XCTAssertEqual(vectors.alertDismiss.invalid.count, 7)

    for vec in vectors.alertDismiss.valid {
      let dismiss = PushAlertDismiss(
        action: "dismiss",
        room: vec.roomId,
        node: vec.nodeName,
        id: vec.id,
        sig: vec.sig
      )
      XCTAssertTrue(
        verifyAlertDismiss(dismiss: dismiss, keychain: keychain),
        "valid dismiss vector \(vec.name) failed verification"
      )

      let dictPayload: [String: Any] = [
        "v": 1,
        "action": "dismiss",
        "room": vec.roomId,
        "node": vec.nodeName,
        "id": vec.id,
        "sig": vec.sig,
      ]
      XCTAssertEqual(PushAlertDismiss.from(userInfo: ["tunn": dictPayload]), dismiss)

      let jsonData = try JSONEncoder().encode(dismiss)
      XCTAssertEqual(PushAlertDismiss.from(userInfo: ["tunn": jsonData]), dismiss)

      let jsonStr = String(decoding: jsonData, as: UTF8.self)
      XCTAssertEqual(PushAlertDismiss.from(userInfo: ["tunn": jsonStr]), dismiss)
    }

    // Non-dismiss payloads return nil from PushAlertDismiss.from(userInfo:).
    XCTAssertNil(PushAlertDismiss.from(userInfo: ["tunn": ["action": "alert", "room": "r", "node": "n", "id": "i", "sig": "s"]]))
    XCTAssertNil(PushAlertDismiss.from(userInfo: [:]))

    // Unsupported version (v != 1) is rejected while v == 1 and v == nil are accepted.
    if let first = vectors.alertDismiss.valid.first {
      let vNil = PushAlertDismiss(
        v: nil,
        action: "dismiss",
        room: first.roomId,
        node: first.nodeName,
        id: first.id,
        sig: first.sig
      )
      XCTAssertTrue(verifyAlertDismiss(dismiss: vNil, keychain: keychain))

      let v2 = PushAlertDismiss(
        v: 2,
        action: "dismiss",
        room: first.roomId,
        node: first.nodeName,
        id: first.id,
        sig: first.sig
      )
      XCTAssertFalse(verifyAlertDismiss(dismiss: v2, keychain: keychain))
    }

    for vec in vectors.alertDismiss.invalid {
      let dismiss = PushAlertDismiss(
        action: "dismiss",
        room: vec.roomId,
        node: vec.nodeName,
        id: vec.id,
        sig: vec.sig
      )
      XCTAssertFalse(
        verifyAlertDismiss(dismiss: dismiss, keychain: keychain),
        "invalid dismiss vector \(vec.name) (\(vec.reason)) unexpectedly verified"
      )
    }
  }

  func testIOSNotificationFallbackAndBadgeHelpers() {
    let dismiss = PushAlertDismiss(
      action: "dismiss",
      room: "hazy-gecko-59",
      node: "workstation-a",
      id: "alert-id-1",
      sig: "c2ln"
    )

    // Decrypted notification (both tunn and tunn_target present).
    let decryptedInfo: [AnyHashable: Any] = [
      "tunn": ["id": "alert-id-1", "room": "hazy-gecko-59", "node": "workstation-a"],
      "tunn_target": ["id": "alert-id-1", "node": "workstation-a", "tab": "pane-1"],
    ]
    XCTAssertTrue(
      deliveredNotificationMatchesDismiss(
        userInfo: decryptedInfo,
        requestIdentifier: "apns-uuid-1",
        dismiss: dismiss
      )
    )

    // Request identifier fallback when tunn dict is absent.
    XCTAssertTrue(
      deliveredNotificationMatchesDismiss(
        userInfo: [:],
        requestIdentifier: "alert-id-1",
        dismiss: dismiss
      )
    )

    // Badge count helper edge cases.
    XCTAssertEqual(desiredBadgeCountAfterRemoval(currentBadge: 0, removedCount: 1, remainingCount: 0), 0)
    XCTAssertEqual(desiredBadgeCountAfterRemoval(currentBadge: 2, removedCount: 0, remainingCount: 0), 0)
    XCTAssertNil(desiredBadgeCountAfterRemoval(currentBadge: 0, removedCount: 0, remainingCount: 0))
    XCTAssertEqual(desiredBadgeCountAfterRemoval(currentBadge: 3, removedCount: 1, remainingCount: 2), 2)
    XCTAssertNil(desiredBadgeCountAfterRemoval(currentBadge: 0, removedCount: 1, remainingCount: 2))
    XCTAssertNil(desiredBadgeCountAfterRemoval(currentBadge: 2, removedCount: 1, remainingCount: 2))
  }

  func testSharedCrossPlatformBehaviorVectors() throws {
    let vectors = try loadBehaviorVectors()
    XCTAssertEqual(vectors.version, 1)

    // 1. dismiss_matching
    XCTAssertGreaterThanOrEqual(vectors.dismissMatching.count, 10)
    for c in vectors.dismissMatching {
      var tunn: [String: Any] = [:]
      if let id = c.notifId { tunn["id"] = id }
      if let room = c.notifRoom { tunn["room"] = room }
      if let node = c.notifNode { tunn["node"] = node }
      let userInfo: [AnyHashable: Any] = tunn.isEmpty ? [:] : ["tunn": tunn]
      let dismiss = PushAlertDismiss(
        action: "dismiss",
        room: c.dismiss.room,
        node: c.dismiss.node,
        id: c.dismiss.id,
        sig: "c2ln"
      )
      let actual = deliveredNotificationMatchesDismiss(
        userInfo: userInfo,
        requestIdentifier: "",
        dismiss: dismiss
      )
      XCTAssertEqual(actual, c.expected, "dismiss_matching[\(c.name)]")
    }

    // 2. room_reconcile
    XCTAssertGreaterThanOrEqual(vectors.roomReconcile.count, 9)
    for c in vectors.roomReconcile {
      var tunn: [String: Any] = [:]
      if let id = c.notifId { tunn["id"] = id }
      if let room = c.notifRoom { tunn["room"] = room }
      if let node = c.notifNode { tunn["node"] = node }
      let userInfo: [AnyHashable: Any] = tunn.isEmpty ? [:] : ["tunn": tunn]
      let actual = deliveredNotificationShouldRemoveForRoomReconcile(
        userInfo: userInfo,
        requestIdentifier: "",
        roomID: c.roomId,
        onlineNodes: Set(c.onlineNodes),
        activeAlertIDs: Set(c.activeAlertIds)
      )
      XCTAssertEqual(actual, c.expected, "room_reconcile[\(c.name)]")
    }

    // 3. alert_presentation
    XCTAssertGreaterThanOrEqual(vectors.alertPresentation.count, 7)
    for c in vectors.alertPresentation {
      let actual = buildPushAlertPresentation(
        node: c.node,
        id: c.id,
        agent: c.agent.pushAlertAgent,
        snippet: c.snippet
      )
      XCTAssertEqual(actual.title, c.expected.title, "alert_presentation[\(c.name)].title")
      XCTAssertEqual(actual.subtitle, c.expected.subtitle, "alert_presentation[\(c.name)].subtitle")
      XCTAssertEqual(actual.body, c.expected.body, "alert_presentation[\(c.name)].body")
      XCTAssertEqual(actual.threadIdentifier, c.expected.threadId, "alert_presentation[\(c.name)].thread_id")
      XCTAssertEqual(actual.snippet, c.expected.snippet, "alert_presentation[\(c.name)].snippet")
      XCTAssertEqual(actual.target, c.expected.target, "alert_presentation[\(c.name)].target")
    }

    // 4. live_summary
    XCTAssertGreaterThanOrEqual(vectors.liveSummary.count, 10)
    for c in vectors.liveSummary {
      let actual = TunnLiveActivityDisplay.from(
        working: c.working,
        blocked: c.blocked,
        error: c.error,
        done: c.done
      )
      XCTAssertEqual(actual.headline, c.expectedTitle, "live_summary[\(c.name)].title")
      XCTAssertEqual(actual.subtitle, c.expectedSubtitle, "live_summary[\(c.name)].subtitle")
      XCTAssertEqual(actual.urgency != .done, c.expectedOngoing, "live_summary[\(c.name)].ongoing")
      XCTAssertEqual(actual.urgency.rawValue, c.expectedUrgency, "live_summary[\(c.name)].urgency")
    }
  }

  // MARK: - Outer APNs Transport Contract (testdata/contracts/push_transport.json)

  func testOuterApnsPushTransportContractMatchesSwiftModels() throws {
    let fixtureURL = repoRootURL().appendingPathComponent("testdata/contracts/push_transport.json")
    let data = try Data(contentsOf: fixtureURL)
    let doc = try XCTUnwrap(JSONSerialization.jsonObject(with: data) as? [String: Any])
    XCTAssertEqual(doc["version"] as? Int, 1)
    XCTAssertEqual(doc["contract"] as? String, "push_transport")

    let apns = try XCTUnwrap(doc["apns"] as? [String: Any])

    // 1. Alert outer APNs payload
    let alertCase = try XCTUnwrap(apns["alert"] as? [String: Any])
    let alertHeaders = try XCTUnwrap(alertCase["headers"] as? [String: String])
    XCTAssertEqual(alertHeaders["apns-push-type"], "alert")
    XCTAssertEqual(alertHeaders["apns-priority"], "10")
    let alertWire = try XCTUnwrap(alertCase["wire"] as? [String: Any])
    let alertAps = try XCTUnwrap(alertWire["aps"] as? [String: Any])
    XCTAssertEqual(alertAps["mutable-content"] as? Int, 1)
    let alertTunn = try XCTUnwrap(alertWire["tunn"] as? [String: Any])
    XCTAssertNil(alertTunn["host_ed25519"], "removed host_ed25519 must not appear in APNs tunn payload")
    XCTAssertNil(PushAlertDismiss.from(userInfo: alertWire))
    let decodedAlert = try XCTUnwrap(PushAlertEnvelope.from(userInfo: alertWire))
    XCTAssertEqual(decodedAlert.v, 1)
    XCTAssertEqual(decodedAlert.id, alertTunn["id"] as? String)
    XCTAssertEqual(decodedAlert.room, alertTunn["room"] as? String)
    XCTAssertEqual(decodedAlert.node, alertTunn["node"] as? String)
    XCTAssertEqual(decodedAlert.ct, alertTunn["ct"] as? String)
    XCTAssertEqual(decodedAlert.sig, alertTunn["sig"] as? String)
    XCTAssertEqual(decodedAlert.keys, ["": try XCTUnwrap(alertTunn["key"] as? String)])

    // 2. Dismiss outer APNs payload
    let dismissCase = try XCTUnwrap(apns["dismiss"] as? [String: Any])
    let dismissHeaders = try XCTUnwrap(dismissCase["headers"] as? [String: String])
    XCTAssertEqual(dismissHeaders["apns-push-type"], "background")
    XCTAssertEqual(dismissHeaders["apns-priority"], "5")
    let dismissWire = try XCTUnwrap(dismissCase["wire"] as? [String: Any])
    let dismissAps = try XCTUnwrap(dismissWire["aps"] as? [String: Any])
    XCTAssertEqual(dismissAps["content-available"] as? Int, 1)
    let dismissTunn = try XCTUnwrap(dismissWire["tunn"] as? [String: Any])
    XCTAssertNil(PushAlertEnvelope.from(userInfo: dismissWire))
    let decodedDismiss = try XCTUnwrap(PushAlertDismiss.from(userInfo: dismissWire))
    XCTAssertEqual(decodedDismiss.v, 1)
    XCTAssertEqual(decodedDismiss.action, "dismiss")
    XCTAssertEqual(decodedDismiss.id, dismissTunn["id"] as? String)
    XCTAssertEqual(decodedDismiss.room, dismissTunn["room"] as? String)
    XCTAssertEqual(decodedDismiss.node, dismissTunn["node"] as? String)
    XCTAssertEqual(decodedDismiss.sig, dismissTunn["sig"] as? String)

    // 3. Live Activity outer APNs payloads (start, update, end)
    let liveCases = try XCTUnwrap(apns["live_activity"] as? [[String: Any]])
    XCTAssertEqual(liveCases.count, 3)
    for row in liveCases {
      let name = try XCTUnwrap(row["name"] as? String)
      let headers = try XCTUnwrap(row["headers"] as? [String: String])
      XCTAssertEqual(headers["apns-push-type"], "liveactivity", "live_activity/\(name)")
      XCTAssertTrue(
        headers["apns-topic"]?.hasSuffix(".push-type.liveactivity") == true,
        "live_activity/\(name) topic"
      )
      let wire = try XCTUnwrap(row["wire"] as? [String: Any])
      let aps = try XCTUnwrap(wire["aps"] as? [String: Any])
      let event = try XCTUnwrap(aps["event"] as? String)
      XCTAssertEqual(event, name, "live_activity/\(name) event")
      XCTAssertNotNil(aps["timestamp"] as? Int, "live_activity/\(name) timestamp")

      if event == "start" {
        XCTAssertEqual(aps["attributes-type"] as? String, "TunnAgentsAttributes")
        XCTAssertNotNil(aps["attributes"] as? [String: Any])
        XCTAssertNotNil(aps["stale-date"] as? Int)
        let alert = try XCTUnwrap(aps["alert"] as? [String: Any])
        XCTAssertEqual(alert["title"] as? String, "tunn.sh")
        XCTAssertEqual(alert["sound"] as? String, "silent.caf")
      } else if event == "update" {
        XCTAssertNotNil(aps["stale-date"] as? Int)
      } else if event == "end" {
        XCTAssertNotNil(aps["dismissal-date"] as? Int)
      }

      let contentStateObj = try XCTUnwrap(aps["content-state"] as? [String: Any])
      let contentStateData = try JSONSerialization.data(withJSONObject: contentStateObj)
      let counts = try JSONDecoder().decode(TunnLiveActivityCounts.self, from: contentStateData)
      XCTAssertEqual(counts.working, contentStateObj["working"] as? Int, "live_activity/\(name)")
      XCTAssertEqual(counts.blocked, contentStateObj["blocked"] as? Int, "live_activity/\(name)")
      XCTAssertEqual(counts.error, contentStateObj["error"] as? Int, "live_activity/\(name)")
      XCTAssertEqual(counts.done, contentStateObj["done"] as? Int, "live_activity/\(name)")

      #if canImport(ActivityKit) && os(iOS)
      if #available(iOS 16.2, *) {
        let state = try JSONDecoder().decode(TunnAgentsAttributes.ContentState.self, from: contentStateData)
        XCTAssertEqual(state.working, counts.working, "live_activity/\(name)")
        XCTAssertEqual(state.blocked, counts.blocked, "live_activity/\(name)")
        XCTAssertEqual(state.error, counts.error, "live_activity/\(name)")
        XCTAssertEqual(state.done, counts.done, "live_activity/\(name)")
        XCTAssertEqual(state.isActive, counts.isActive, "live_activity/\(name)")
        XCTAssertEqual(state.display, TunnLiveActivityDisplay.from(counts), "live_activity/\(name)")
      }
      #endif
    }
  }
}
