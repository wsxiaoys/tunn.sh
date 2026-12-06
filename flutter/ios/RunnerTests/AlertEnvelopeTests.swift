import CryptoKit
import Foundation
import XCTest

final class AlertEnvelopeTests: XCTestCase {
  private struct GoldenVector: Decodable {
    let hostSeed: String
    let recipientSeed: String
    let roomID: String
    let nodeName: String
    let id: String
    let plaintext: String
    let ct: String
    let sig: String
    let keys: [String: String]

    enum CodingKeys: String, CodingKey {
      case hostSeed = "host_seed"
      case recipientSeed = "recipient_seed"
      case roomID = "room_id"
      case nodeName = "node_name"
      case id
      case plaintext
      case ct
      case sig
      case keys
    }
  }

  private func loadGoldenFixture() throws -> (GoldenVector, PushAlertEnvelope, SharedPushKeychain) {
    let testFileURL = URL(fileURLWithPath: #filePath)
    let repoRoot = testFileURL
      .deletingLastPathComponent() // RunnerTests
      .deletingLastPathComponent() // ios
      .deletingLastPathComponent() // flutter
      .deletingLastPathComponent() // repo root
    let fixtureURL = repoRoot.appendingPathComponent("internal/proto/testdata/alert_envelope.json")
    let data = try Data(contentsOf: fixtureURL)
    let vec = try JSONDecoder().decode(GoldenVector.self, from: data)

    guard let recipSeed = hexDecode(vec.recipientSeed, expectedBytes: 32) else {
      XCTFail("invalid recipient_seed hex")
      throw NSError(domain: "AlertEnvelopeTests", code: 1)
    }
    guard let hostSeed = hexDecode(vec.hostSeed, expectedBytes: 32) else {
      XCTFail("invalid host_seed hex")
      throw NSError(domain: "AlertEnvelopeTests", code: 2)
    }

    // Recipient X25519 private scalar = SHA512(recipient_seed)[0..<32], unclamped.
    let recipScalar = Data(SHA512.hash(data: recipSeed)).prefix(32)
    let hostPriv = try Curve25519.Signing.PrivateKey(rawRepresentation: hostSeed)
    let hostPub = hostPriv.publicKey.rawRepresentation

    let keychain = SharedPushKeychain(
      x25519Priv: hexEncode(Data(recipScalar)),
      roomID: vec.roomID,
      nodes: [vec.nodeName: hexEncode(hostPub)]
    )
    let envelope = PushAlertEnvelope(
      room: vec.roomID,
      node: vec.nodeName,
      id: vec.id,
      ct: vec.ct,
      sig: vec.sig,
      keys: vec.keys
    )
    return (vec, envelope, keychain)
  }

  private func hexEncode(_ data: Data) -> String {
    data.map { String(format: "%02x", $0) }.joined()
  }

  func testGoldenVectorOpens() throws {
    let (_, envelope, keychain) = try loadGoldenFixture()
    let presentation = openAlert(envelope: envelope, keychain: keychain)
    XCTAssertNotNil(presentation)
    guard let presentation = presentation else { return }

    // The golden vector has no `app` field, so title is just the node name.
    XCTAssertEqual(presentation.title, "mac-studio")
    XCTAssertEqual(presentation.subtitle, "Permission required")
    XCTAssertEqual(presentation.body, "fix bug")
    XCTAssertEqual(presentation.threadIdentifier, "mac-studio:pane-1")
    XCTAssertEqual(presentation.agent.tab, "pane-1")
    XCTAssertEqual(presentation.agent.state, "blocked")
    XCTAssertEqual(presentation.agent.kind, "permission")
    XCTAssertEqual(presentation.agent.workspace, "ws-1")
    XCTAssertEqual(presentation.agent.workspaceLabel, "api")
    XCTAssertEqual(presentation.target["node"], "mac-studio")
    XCTAssertEqual(presentation.target["tab"], "pane-1")
    XCTAssertEqual(presentation.target["state"], "blocked")
    XCTAssertEqual(presentation.target["since"], "2026-12-04T12:00:00Z")
  }

  func testTamperedCTRejected() throws {
    let (_, envelope, keychain) = try loadGoldenFixture()
    guard var ctBytes = Data(base64Encoded: envelope.ct), !ctBytes.isEmpty else {
      XCTFail("golden ct is not valid base64")
      return
    }
    ctBytes[ctBytes.count - 1] ^= 0x01
    let tampered = PushAlertEnvelope(
      room: envelope.room,
      node: envelope.node,
      id: envelope.id,
      ct: ctBytes.base64EncodedString(),
      sig: envelope.sig,
      keys: envelope.keys
    )
    XCTAssertNil(openAlert(envelope: tampered, keychain: keychain))
  }

  func testUnknownNodeRejected() throws {
    let (_, envelope, keychain) = try loadGoldenFixture()
    let unknownNode = PushAlertEnvelope(
      room: envelope.room,
      node: "untrusted-host",
      id: envelope.id,
      ct: envelope.ct,
      sig: envelope.sig,
      keys: envelope.keys
    )
    XCTAssertNil(openAlert(envelope: unknownNode, keychain: keychain))
  }

  func testWrongRoomRejected() throws {
    let (_, envelope, keychain) = try loadGoldenFixture()
    let wrongRoom = PushAlertEnvelope(
      room: "other-room-99",
      node: envelope.node,
      id: envelope.id,
      ct: envelope.ct,
      sig: envelope.sig,
      keys: envelope.keys
    )
    XCTAssertNil(openAlert(envelope: wrongRoom, keychain: keychain))
  }
}
