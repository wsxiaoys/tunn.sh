import CryptoKit
import Foundation
import XCTest

final class AlertEnvelopeTests: XCTestCase {
  private struct EnvelopeVectors: Decodable {
    let version: Int
    let identities: Identities
    let alertEnvelope: AlertEnvelopeSection
    let alertDismiss: AlertDismissSection

    enum CodingKeys: String, CodingKey {
      case version
      case identities
      case alertEnvelope = "alert_envelope"
      case alertDismiss = "alert_dismiss"
    }
  }

  private struct Identities: Decodable {
    let host: HostIdentity
    let recipient: RecipientIdentity
    let otherRecipient: RecipientIdentity

    enum CodingKeys: String, CodingKey {
      case host
      case recipient
      case otherRecipient = "other_recipient"
    }
  }

  private struct HostIdentity: Decodable {
    let seed: String
    let ed25519Pub: String
    let sshPub: String

    enum CodingKeys: String, CodingKey {
      case seed
      case ed25519Pub = "ed25519_pub"
      case sshPub = "ssh_pub"
    }
  }

  private struct RecipientIdentity: Decodable {
    let seed: String
    let ed25519Pub: String
    let sshPub: String
    let fingerprint: String
    let x25519PrivUnclamped: String
    let x25519Pub: String

    enum CodingKeys: String, CodingKey {
      case seed
      case ed25519Pub = "ed25519_pub"
      case sshPub = "ssh_pub"
      case fingerprint
      case x25519PrivUnclamped = "x25519_priv_unclamped"
      case x25519Pub = "x25519_pub"
    }
  }

  private struct AlertEnvelopeSection: Decodable {
    let domainPrefix: String
    let dekInfo: String
    let valid: [ValidAlertVector]
    let invalid: [InvalidAlertVector]

    enum CodingKeys: String, CodingKey {
      case domainPrefix = "domain_prefix"
      case dekInfo = "dek_info"
      case valid
      case invalid
    }
  }

  private struct ExpectedPresentation: Decodable {
    let title: String
    let subtitle: String
    let body: String
    let threadID: String

    enum CodingKeys: String, CodingKey {
      case title
      case subtitle
      case body
      case threadID = "thread_id"
    }
  }

  private struct ValidAlertVector: Decodable {
    let name: String
    let roomID: String
    let nodeName: String
    let id: String
    let plaintext: String
    let ct: String
    let sig: String
    let keys: [String: String]
    let expectedAgent: PushAlertAgent
    let expectedSnippet: String?
    let expectedPresentation: ExpectedPresentation

    enum CodingKeys: String, CodingKey {
      case name
      case roomID = "room_id"
      case nodeName = "node_name"
      case id
      case plaintext
      case ct
      case sig
      case keys
      case expectedAgent = "expected_agent"
      case expectedSnippet = "expected_snippet"
      case expectedPresentation = "expected_presentation"
    }
  }

  private struct InvalidAlertVector: Decodable {
    let name: String
    let reason: String
    let roomID: String
    let nodeName: String
    let id: String
    let ct: String
    let sig: String
    let keys: [String: String]

    enum CodingKeys: String, CodingKey {
      case name
      case reason
      case roomID = "room_id"
      case nodeName = "node_name"
      case id
      case ct
      case sig
      case keys
    }
  }

  private struct AlertDismissSection: Decodable {
    let domainPrefix: String
    let valid: [ValidDismissVector]
    let invalid: [InvalidDismissVector]

    enum CodingKeys: String, CodingKey {
      case domainPrefix = "domain_prefix"
      case valid
      case invalid
    }
  }

  private struct ValidDismissVector: Decodable {
    let name: String
    let roomID: String
    let nodeName: String
    let id: String
    let sig: String

    enum CodingKeys: String, CodingKey {
      case name
      case roomID = "room_id"
      case nodeName = "node_name"
      case id
      case sig
    }
  }

  private struct InvalidDismissVector: Decodable {
    let name: String
    let reason: String
    let roomID: String
    let nodeName: String
    let id: String
    let sig: String

    enum CodingKeys: String, CodingKey {
      case name
      case reason
      case roomID = "room_id"
      case nodeName = "node_name"
      case id
      case sig
    }
  }

  private struct BehaviorVectors: Decodable {
    let version: Int
    let dismissMatching: [DismissMatchingCase]
    let roomReconcile: [RoomReconcileCase]
    let alertPresentation: [AlertPresentationCase]
    let liveSummary: [LiveSummaryCase]

    enum CodingKeys: String, CodingKey {
      case version
      case dismissMatching = "dismiss_matching"
      case roomReconcile = "room_reconcile"
      case alertPresentation = "alert_presentation"
      case liveSummary = "live_summary"
    }
  }

  private struct DismissMatchingTarget: Decodable {
    let id: String
    let room: String
    let node: String
  }

  private struct DismissMatchingCase: Decodable {
    let name: String
    let notifID: String?
    let notifRoom: String?
    let notifNode: String?
    let dismiss: DismissMatchingTarget
    let expected: Bool

    enum CodingKeys: String, CodingKey {
      case name
      case notifID = "notif_id"
      case notifRoom = "notif_room"
      case notifNode = "notif_node"
      case dismiss
      case expected
    }
  }

  private struct RoomReconcileCase: Decodable {
    let name: String
    let notifID: String?
    let notifRoom: String?
    let notifNode: String?
    let roomID: String
    let onlineNodes: [String]
    let activeAlertIDs: [String]
    let expected: Bool

    enum CodingKeys: String, CodingKey {
      case name
      case notifID = "notif_id"
      case notifRoom = "notif_room"
      case notifNode = "notif_node"
      case roomID = "room_id"
      case onlineNodes = "online_nodes"
      case activeAlertIDs = "active_alert_ids"
      case expected
    }
  }

  private struct ExpectedAlertPresentationBehavior: Decodable {
    let title: String
    let subtitle: String
    let body: String
    let threadID: String
    let snippet: String?
    let target: [String: String]

    enum CodingKeys: String, CodingKey {
      case title
      case subtitle
      case body
      case threadID = "thread_id"
      case snippet
      case target
    }
  }

  private struct AlertPresentationCase: Decodable {
    let name: String
    let node: String
    let id: String
    let agent: PushAlertAgent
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

    enum CodingKeys: String, CodingKey {
      case name
      case working
      case blocked
      case error
      case done
      case expectedTitle = "expected_title"
      case expectedSubtitle = "expected_subtitle"
      case expectedOngoing = "expected_ongoing"
      case expectedUrgency = "expected_urgency"
    }
  }

  private func repoRootURL() -> URL {
    let testFileURL = URL(fileURLWithPath: #filePath)
    return testFileURL
      .deletingLastPathComponent() // RunnerTests
      .deletingLastPathComponent() // ios
      .deletingLastPathComponent() // flutter
      .deletingLastPathComponent() // repo root
  }

  private func loadVectors() throws -> EnvelopeVectors {
    let fixtureURL = repoRootURL().appendingPathComponent("testdata/envelopes/vectors.json")
    let data = try Data(contentsOf: fixtureURL)
    return try JSONDecoder().decode(EnvelopeVectors.self, from: data)
  }

  private func loadBehaviorVectors() throws -> BehaviorVectors {
    let fixtureURL = repoRootURL().appendingPathComponent("testdata/envelopes/behavior_vectors.json")
    let data = try Data(contentsOf: fixtureURL)
    return try JSONDecoder().decode(BehaviorVectors.self, from: data)
  }

  private func makeKeychain(from vectors: EnvelopeVectors) -> SharedPushKeychain {
    let firstValid = vectors.alertEnvelope.valid[0]
    return SharedPushKeychain(
      x25519Priv: vectors.identities.recipient.x25519PrivUnclamped,
      roomID: firstValid.roomID,
      nodes: [firstValid.nodeName: vectors.identities.host.ed25519Pub]
    )
  }

  private func hexEncode(_ data: Data) -> String {
    data.map { String(format: "%02x", $0) }.joined()
  }

  func testIdentityDerivationsMatchGoldenFixture() throws {
    let vectors = try loadVectors()

    guard let hostSeed = hexDecode(vectors.identities.host.seed, expectedBytes: 32) else {
      XCTFail("invalid host seed hex")
      return
    }
    let hostPriv = try Curve25519.Signing.PrivateKey(rawRepresentation: hostSeed)
    XCTAssertEqual(hexEncode(hostPriv.publicKey.rawRepresentation), vectors.identities.host.ed25519Pub)

    let recipients: [(String, RecipientIdentity)] = [
      ("recipient", vectors.identities.recipient),
      ("other_recipient", vectors.identities.otherRecipient),
    ]
    for (label, recip) in recipients {
      guard let seed = hexDecode(recip.seed, expectedBytes: 32) else {
        XCTFail("invalid \(label) seed hex")
        return
      }
      let signingPriv = try Curve25519.Signing.PrivateKey(rawRepresentation: seed)
      XCTAssertEqual(
        hexEncode(signingPriv.publicKey.rawRepresentation),
        recip.ed25519Pub,
        "\(label) ed25519_pub mismatch"
      )

      let unclamped = Data(SHA512.hash(data: seed).prefix(32))
      XCTAssertEqual(
        hexEncode(unclamped),
        recip.x25519PrivUnclamped,
        "\(label) x25519_priv_unclamped mismatch"
      )

      let kaPriv = try Curve25519.KeyAgreement.PrivateKey(rawRepresentation: unclamped)
      XCTAssertEqual(
        hexEncode(kaPriv.publicKey.rawRepresentation),
        recip.x25519Pub,
        "\(label) x25519_pub mismatch"
      )
    }
  }

  func testValidAlertVectorsOpenAndRoundTripUserInfo() throws {
    let vectors = try loadVectors()
    let keychain = makeKeychain(from: vectors)
    XCTAssertGreaterThanOrEqual(vectors.alertEnvelope.valid.count, 5)

    for vec in vectors.alertEnvelope.valid {
      let envelope = PushAlertEnvelope(
        room: vec.roomID,
        node: vec.nodeName,
        id: vec.id,
        ct: vec.ct,
        sig: vec.sig,
        keys: vec.keys
      )

      // Verify PushAlertEnvelope.from(userInfo:) for both Dictionary and Data forms.
      let dictPayload: [String: Any] = [
        "room": vec.roomID,
        "node": vec.nodeName,
        "id": vec.id,
        "ct": vec.ct,
        "sig": vec.sig,
        "keys": vec.keys,
      ]
      let fromDict = PushAlertEnvelope.from(userInfo: ["tunn": dictPayload])
      XCTAssertEqual(fromDict, envelope, "from(userInfo: dict) failed for \(vec.name)")

      let jsonData = try JSONEncoder().encode(envelope)
      let fromData = PushAlertEnvelope.from(userInfo: ["tunn": jsonData])
      XCTAssertEqual(fromData, envelope, "from(userInfo: data) failed for \(vec.name)")

      let presentation = openAlert(envelope: envelope, keychain: keychain)
      XCTAssertNotNil(presentation, "openAlert returned nil for valid vector \(vec.name)")
      guard let presentation = presentation else { continue }

      XCTAssertEqual(presentation.title, vec.expectedPresentation.title, vec.name)
      XCTAssertEqual(presentation.subtitle, vec.expectedPresentation.subtitle, vec.name)
      XCTAssertEqual(presentation.body, vec.expectedPresentation.body, vec.name)
      XCTAssertEqual(presentation.threadIdentifier, vec.expectedPresentation.threadID, vec.name)

      XCTAssertEqual(presentation.target["id"], vec.id, vec.name)
      XCTAssertEqual(presentation.target["node"], vec.nodeName, vec.name)
      XCTAssertEqual(presentation.target["tab"], vec.expectedAgent.tab, vec.name)
      XCTAssertEqual(presentation.target["state"], vec.expectedAgent.state, vec.name)
      XCTAssertEqual(presentation.target["since"], vec.expectedAgent.since ?? "", vec.name)
      XCTAssertEqual(presentation.target["snippet"], vec.expectedSnippet, vec.name)
      XCTAssertEqual(presentation.snippet, vec.expectedSnippet, vec.name)

      XCTAssertEqual(presentation.agent.tab, vec.expectedAgent.tab, vec.name)
      XCTAssertEqual(presentation.agent.title, vec.expectedAgent.title, vec.name)
      XCTAssertEqual(presentation.agent.app, vec.expectedAgent.app, vec.name)
      XCTAssertEqual(presentation.agent.workspace, vec.expectedAgent.workspace, vec.name)
      XCTAssertEqual(presentation.agent.workspaceLabel, vec.expectedAgent.workspaceLabel, vec.name)
      XCTAssertEqual(presentation.agent.cwd, vec.expectedAgent.cwd, vec.name)
      XCTAssertEqual(presentation.agent.cwdLabel, vec.expectedAgent.cwdLabel, vec.name)
      XCTAssertEqual(presentation.agent.state, vec.expectedAgent.state, vec.name)
      XCTAssertEqual(presentation.agent.kind, vec.expectedAgent.kind, vec.name)
      XCTAssertEqual(presentation.agent.msg, vec.expectedAgent.msg, vec.name)
      XCTAssertEqual(presentation.agent.since, vec.expectedAgent.since, vec.name)
    }
  }

  /// Verifies the exact APNs wire payload emitted by `internal/push/apns.go`:
  /// `tunn` carries `v: 1`, `host_ed25519`, and a single wrapped DEK under
  /// singular `"key"` (never `"keys"`).
  func testAPNsSingleKeyWireFormatOpensAllValidVectors() throws {
    let vectors = try loadVectors()
    let keychain = makeKeychain(from: vectors)
    let recipientFP = vectors.identities.recipient.fingerprint
    let otherFP = vectors.identities.otherRecipient.fingerprint

    for vec in vectors.alertEnvelope.valid {
      guard let recipientKey = vec.keys[recipientFP] else {
        XCTFail("vector \(vec.name) missing recipient key \(recipientFP)")
        continue
      }

      let apnsTunnDict: [String: Any] = [
        "v": 1,
        "id": vec.id,
        "room": vec.roomID,
        "node": vec.nodeName,
        "host_ed25519": vectors.identities.host.sshPub,
        "ct": vec.ct,
        "sig": vec.sig,
        "key": recipientKey,
      ]

      let expected = PushAlertEnvelope(
        v: 1,
        room: vec.roomID,
        node: vec.nodeName,
        id: vec.id,
        ct: vec.ct,
        sig: vec.sig,
        key: recipientKey
      )

      // Dictionary form (exact shape APNs hands to NotificationService userInfo).
      let fromDict = PushAlertEnvelope.from(userInfo: ["tunn": apnsTunnDict])
      XCTAssertEqual(fromDict, expected, "APNs dict decode failed for \(vec.name)")

      // JSON Data and String forms.
      let rawJSON = try JSONSerialization.data(withJSONObject: apnsTunnDict)
      XCTAssertEqual(
        PushAlertEnvelope.from(userInfo: ["tunn": rawJSON]),
        expected,
        "APNs data decode failed for \(vec.name)"
      )
      let jsonStr = String(decoding: rawJSON, as: UTF8.self)
      XCTAssertEqual(
        PushAlertEnvelope.from(userInfo: ["tunn": jsonStr]),
        expected,
        "APNs string decode failed for \(vec.name)"
      )

      // Codable encode/decode round-trip on the singular-key envelope.
      let encoded = try JSONEncoder().encode(expected)
      XCTAssertEqual(
        PushAlertEnvelope.from(userInfo: ["tunn": encoded]),
        expected,
        "Codable round-trip failed for \(vec.name)"
      )

      guard let envelope = fromDict else { continue }
      let presentation = openAlert(envelope: envelope, keychain: keychain)
      XCTAssertNotNil(presentation, "openAlert returned nil for APNs single-key vector \(vec.name)")
      guard let presentation = presentation else { continue }

      XCTAssertEqual(presentation.title, vec.expectedPresentation.title, vec.name)
      XCTAssertEqual(presentation.subtitle, vec.expectedPresentation.subtitle, vec.name)
      XCTAssertEqual(presentation.body, vec.expectedPresentation.body, vec.name)
      XCTAssertEqual(presentation.threadIdentifier, vec.expectedPresentation.threadID, vec.name)
      XCTAssertEqual(presentation.snippet, vec.expectedSnippet, vec.name)
      XCTAssertEqual(presentation.target["snippet"], vec.expectedSnippet, vec.name)
    }

    // Edge cases on singular "key" and version field.
    let first = vectors.alertEnvelope.valid[0]
    let validKey = try XCTUnwrap(first.keys[recipientFP])

    // Missing both "key" and "keys" fails decoding.
    XCTAssertNil(PushAlertEnvelope.from(userInfo: [
      "tunn": [
        "v": 1,
        "id": first.id,
        "room": first.roomID,
        "node": first.nodeName,
        "ct": first.ct,
        "sig": first.sig,
      ] as [String: Any],
    ]))

    // Non-string "key" fails decoding.
    XCTAssertNil(PushAlertEnvelope.from(userInfo: [
      "tunn": [
        "v": 1,
        "id": first.id,
        "room": first.roomID,
        "node": first.nodeName,
        "ct": first.ct,
        "sig": first.sig,
        "key": 123,
      ] as [String: Any],
    ]))

    // Empty "key" decodes with empty keys and is rejected by openAlert.
    let emptyKeyEnv = try XCTUnwrap(PushAlertEnvelope.from(userInfo: [
      "tunn": [
        "v": 1,
        "id": first.id,
        "room": first.roomID,
        "node": first.nodeName,
        "ct": first.ct,
        "sig": first.sig,
        "key": "",
      ] as [String: Any],
    ]))
    XCTAssertTrue(emptyKeyEnv.keys.isEmpty)
    XCTAssertNil(openAlert(envelope: emptyKeyEnv, keychain: keychain))

    // Unsupported integer versions (v == 0, v == 2) are rejected by openAlert.
    for badV in [0, 2] {
      let badVEnv = try XCTUnwrap(PushAlertEnvelope.from(userInfo: [
        "tunn": [
          "v": badV,
          "id": first.id,
          "room": first.roomID,
          "node": first.nodeName,
          "ct": first.ct,
          "sig": first.sig,
          "key": validKey,
        ] as [String: Any],
      ]))
      XCTAssertEqual(badVEnv.v, badV)
      XCTAssertNil(openAlert(envelope: badVEnv, keychain: keychain))
    }

    // Non-integer "v" values (string, bool, fractional float) fail decoding.
    for invalidV in ["1", true, 1.5] as [Any] {
      XCTAssertNil(PushAlertEnvelope.from(userInfo: [
        "tunn": [
          "v": invalidV,
          "id": first.id,
          "room": first.roomID,
          "node": first.nodeName,
          "ct": first.ct,
          "sig": first.sig,
          "key": validKey,
        ] as [String: Any],
      ]))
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
        "room": wrongRecipVec.roomID,
        "node": wrongRecipVec.nodeName,
        "ct": wrongRecipVec.ct,
        "sig": wrongRecipVec.sig,
        "key": otherKey,
      ] as [String: Any],
    ]))
    XCTAssertNil(openAlert(envelope: wrongRecipEnv, keychain: keychain))

    // Explicit null "keys" falls through to singular "key".
    let nullKeysEnv = try XCTUnwrap(PushAlertEnvelope.from(userInfo: [
      "tunn": [
        "v": 1,
        "id": first.id,
        "room": first.roomID,
        "node": first.nodeName,
        "ct": first.ct,
        "sig": first.sig,
        "keys": NSNull(),
        "key": validKey,
      ] as [String: Any],
    ]))
    XCTAssertNotNil(openAlert(envelope: nullKeysEnv, keychain: keychain))
  }

  func testOpenAlertDeduplicatesMsgAlreadyInSnippet() throws {
    let vectors = try loadVectors()
    let keychain = makeKeychain(from: vectors)

    guard let hostSeed = hexDecode(vectors.identities.host.seed, expectedBytes: 32),
          let recipXPubBytes = hexDecode(vectors.identities.recipient.x25519Pub, expectedBytes: 32)
    else {
      XCTFail("failed to decode test identity hex")
      return
    }
    let hostPriv = try Curve25519.Signing.PrivateKey(rawRepresentation: hostSeed)
    let recipXPub = try Curve25519.KeyAgreement.PublicKey(rawRepresentation: recipXPubBytes)

    let room = vectors.alertEnvelope.valid[0].roomID
    let node = vectors.alertEnvelope.valid[0].nodeName
    let id = "dedup0123456789abcdef0123456789a"
    let snippet = "Approve migration?\n❯ 1. Yes\n2. No"
    let payloadJSON = """
    {"v":1,"agent":{"tab":"pane-dedup","title":"db migrate","app":"claude","state":"blocked","kind":"question","msg":"approve migration?","since":"2026-12-04T12:25:00Z"},"snippet":"Approve migration?\\n❯ 1. Yes\\n2. No"}
    """
    let dek = SymmetricKey(size: .bits256)
    let aad = Data("tunn-alert-v1:\(room):\(id)".utf8)
    let sealedPayload = try ChaChaPoly.seal(Data(payloadJSON.utf8), using: dek, authenticating: aad)
    let ct = sealedPayload.combined.base64EncodedString()

    let ephPriv = Curve25519.KeyAgreement.PrivateKey()
    let shared = try ephPriv.sharedSecretFromKeyAgreement(with: recipXPub)
    var salt = Data(capacity: 64)
    salt.append(ephPriv.publicKey.rawRepresentation)
    salt.append(recipXPub.rawRepresentation)
    let wrapKey = shared.hkdfDerivedSymmetricKey(
      using: SHA256.self,
      salt: salt,
      sharedInfo: Data("tunn-alert-dek-v1".utf8),
      outputByteCount: 32
    )
    let dekData = dek.withUnsafeBytes { Data($0) }
    let wrappedDEKBox = try ChaChaPoly.seal(dekData, using: wrapKey)
    var wrappedRaw = Data(ephPriv.publicKey.rawRepresentation)
    wrappedRaw.append(wrappedDEKBox.combined)

    let sigMsg = Data("tunn-alert-v1:\(room):\(id):\(ct)".utf8)
    let sig = try hostPriv.signature(for: sigMsg).base64EncodedString()

    let envelope = PushAlertEnvelope(
      room: room,
      node: node,
      id: id,
      ct: ct,
      sig: sig,
      keys: [vectors.identities.recipient.fingerprint: wrappedRaw.base64EncodedString()]
    )

    let presentation = openAlert(envelope: envelope, keychain: keychain)
    XCTAssertNotNil(presentation)
    XCTAssertEqual(presentation?.snippet, snippet)
    XCTAssertEqual(presentation?.body, snippet)
  }

  func testInvalidAlertVectorsRejected() throws {
    let vectors = try loadVectors()
    let keychain = makeKeychain(from: vectors)
    XCTAssertEqual(vectors.alertEnvelope.invalid.count, 9)

    for vec in vectors.alertEnvelope.invalid {
      let envelope = PushAlertEnvelope(
        room: vec.roomID,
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
        room: vec.roomID,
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
        "room": vec.roomID,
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
        room: first.roomID,
        node: first.nodeName,
        id: first.id,
        sig: first.sig
      )
      XCTAssertTrue(verifyAlertDismiss(dismiss: vNil, keychain: keychain))

      let v2 = PushAlertDismiss(
        v: 2,
        action: "dismiss",
        room: first.roomID,
        node: first.nodeName,
        id: first.id,
        sig: first.sig
      )
      XCTAssertFalse(verifyAlertDismiss(dismiss: v2, keychain: keychain))
    }

    for vec in vectors.alertDismiss.invalid {
      let dismiss = PushAlertDismiss(
        action: "dismiss",
        room: vec.roomID,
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

  func testDeliveredNotificationMatchingAndReconcileAndBadgeHelpers() {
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

    // Fallback undecrypted notification (only tunn present).
    let fallbackInfo: [AnyHashable: Any] = [
      "tunn": ["id": "alert-id-1", "room": "hazy-gecko-59", "node": "workstation-a"],
    ]
    XCTAssertTrue(
      deliveredNotificationMatchesDismiss(
        userInfo: fallbackInfo,
        requestIdentifier: "apns-uuid-2",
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

    // Mismatched id, room, or node must NOT match.
    XCTAssertFalse(
      deliveredNotificationMatchesDismiss(
        userInfo: ["tunn": ["id": "alert-id-2", "room": "hazy-gecko-59", "node": "workstation-a"]],
        requestIdentifier: "apns-uuid-3",
        dismiss: dismiss
      )
    )
    XCTAssertFalse(
      deliveredNotificationMatchesDismiss(
        userInfo: ["tunn": ["id": "alert-id-1", "room": "other-room", "node": "workstation-a"]],
        requestIdentifier: "apns-uuid-4",
        dismiss: dismiss
      )
    )
    XCTAssertFalse(
      deliveredNotificationMatchesDismiss(
        userInfo: ["tunn": ["id": "alert-id-1", "room": "hazy-gecko-59", "node": "workstation-b"]],
        requestIdentifier: "apns-uuid-5",
        dismiss: dismiss
      )
    )

    // Room reconcile: online resolved -> remove; online active -> keep; offline -> keep; other room -> keep.
    let onlineNodes: Set<String> = ["workstation-a"]
    let activeIDs: Set<String> = ["alert-id-new"]

    XCTAssertTrue(
      deliveredNotificationShouldRemoveForRoomReconcile(
        userInfo: ["tunn": ["id": "alert-id-old", "room": "hazy-gecko-59", "node": "workstation-a"]],
        requestIdentifier: "req-1",
        roomID: "hazy-gecko-59",
        onlineNodes: onlineNodes,
        activeAlertIDs: activeIDs
      )
    )
    XCTAssertFalse(
      deliveredNotificationShouldRemoveForRoomReconcile(
        userInfo: ["tunn": ["id": "alert-id-new", "room": "hazy-gecko-59", "node": "workstation-a"]],
        requestIdentifier: "req-2",
        roomID: "hazy-gecko-59",
        onlineNodes: onlineNodes,
        activeAlertIDs: activeIDs
      )
    )
    XCTAssertFalse(
      deliveredNotificationShouldRemoveForRoomReconcile(
        userInfo: ["tunn": ["id": "alert-id-offline", "room": "hazy-gecko-59", "node": "offline-node"]],
        requestIdentifier: "req-3",
        roomID: "hazy-gecko-59",
        onlineNodes: onlineNodes,
        activeAlertIDs: activeIDs
      )
    )
    XCTAssertFalse(
      deliveredNotificationShouldRemoveForRoomReconcile(
        userInfo: ["tunn": ["id": "alert-id-other", "room": "other-room", "node": "workstation-a"]],
        requestIdentifier: "req-4",
        roomID: "hazy-gecko-59",
        onlineNodes: onlineNodes,
        activeAlertIDs: activeIDs
      )
    )
    XCTAssertFalse(
      deliveredNotificationShouldRemoveForRoomReconcile(
        userInfo: [:],
        requestIdentifier: "req-5",
        roomID: "hazy-gecko-59",
        onlineNodes: onlineNodes,
        activeAlertIDs: activeIDs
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
      if let id = c.notifID { tunn["id"] = id }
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
      if let id = c.notifID { tunn["id"] = id }
      if let room = c.notifRoom { tunn["room"] = room }
      if let node = c.notifNode { tunn["node"] = node }
      let userInfo: [AnyHashable: Any] = tunn.isEmpty ? [:] : ["tunn": tunn]
      let actual = deliveredNotificationShouldRemoveForRoomReconcile(
        userInfo: userInfo,
        requestIdentifier: "",
        roomID: c.roomID,
        onlineNodes: Set(c.onlineNodes),
        activeAlertIDs: Set(c.activeAlertIDs)
      )
      XCTAssertEqual(actual, c.expected, "room_reconcile[\(c.name)]")
    }

    // 3. alert_presentation
    XCTAssertGreaterThanOrEqual(vectors.alertPresentation.count, 7)
    for c in vectors.alertPresentation {
      let actual = buildPushAlertPresentation(
        node: c.node,
        id: c.id,
        agent: c.agent,
        snippet: c.snippet
      )
      XCTAssertEqual(actual.title, c.expected.title, "alert_presentation[\(c.name)].title")
      XCTAssertEqual(actual.subtitle, c.expected.subtitle, "alert_presentation[\(c.name)].subtitle")
      XCTAssertEqual(actual.body, c.expected.body, "alert_presentation[\(c.name)].body")
      XCTAssertEqual(actual.threadIdentifier, c.expected.threadID, "alert_presentation[\(c.name)].thread_id")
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
}
