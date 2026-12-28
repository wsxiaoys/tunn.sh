import CryptoKit
import Foundation
import Security
import XCTest

final class HardwareKeyStoreTests: XCTestCase {
  // MARK: - Golden Vector Fixtures (`testdata/envelopes/p256_vectors.json`)

  private struct P256Vectors: Decodable {
    let version: Int
    let dekInfo: String
    let identities: Identities
    let dekWrapP256: [DEKWrapVector]
    let alertEnvelope: AlertEnvelopeSection
  }

  private struct Identities: Decodable {
    let host: HostIdentity
    let recipientP256: P256Identity
    let otherRecipientP256: P256Identity
    let recipientEd25519: Ed25519Identity
  }

  private struct HostIdentity: Decodable {
    let seed: String
    let ed25519Pub: String
    let sshPub: String
  }

  private struct P256Identity: Decodable {
    let privScalar: String
    let pubUncompressed: String
    let sshPub: String
    let fingerprint: String
  }

  private struct Ed25519Identity: Decodable {
    let seed: String
    let ed25519Pub: String
    let sshPub: String
    let fingerprint: String
    let x25519PrivUnclamped: String
    let x25519Pub: String
  }

  private struct DEKWrapVector: Decodable {
    let name: String
    let dek: String
    let ephPrivScalar: String
    let ephPubUncompressed: String
    let recipPubUncompressed: String
    let sharedSecret: String
    let salt: String
    let info: String
    let wrapKey: String
    let wrapNonce: String
    let wrappedDekHex: String
    let wrappedDekB64: String
  }

  private struct AlertEnvelopeSection: Decodable {
    let domainPrefix: String
    let dekInfo: String
    let valid: [ValidAlertVector]
    let invalid: [InvalidAlertVector]
  }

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

  private var savedAccessGroupResolver: (() -> String?)!

  override func setUp() {
    super.setUp()
    savedAccessGroupResolver = TunnSharedKeychain.accessGroupResolver
    TunnSharedKeychain.resetCacheForTesting()
    TunnHardwareLibtunnCallbacks.resetHandlersForTesting()
  }

  override func tearDown() {
    TunnSharedKeychain.accessGroupResolver = savedAccessGroupResolver
    TunnSharedKeychain.resetCacheForTesting()
    TunnHardwareLibtunnCallbacks.resetHandlersForTesting()
    super.tearDown()
  }

  private func repoRootURL() -> URL {
    URL(fileURLWithPath: #filePath)
      .deletingLastPathComponent() // RunnerTests
      .deletingLastPathComponent() // ios
      .deletingLastPathComponent() // flutter
      .deletingLastPathComponent() // repo root
  }

  private func loadP256Vectors() throws -> P256Vectors {
    let url = repoRootURL().appendingPathComponent("testdata/envelopes/p256_vectors.json")
    let data = try Data(contentsOf: url)
    let decoder = JSONDecoder()
    decoder.keyDecodingStrategy = .convertFromSnakeCase
    return try decoder.decode(P256Vectors.self, from: data)
  }

  private func makeSoftwareP256Decryptor(
    from identity: P256Identity,
    onECDH: (() -> Void)? = nil
  ) throws -> P256AlertDecryptor {
    let privBytes = try XCTUnwrap(hexDecode(identity.privScalar, expectedBytes: 32))
    let privKey = try P256.KeyAgreement.PrivateKey(rawRepresentation: privBytes)
    let pubBytes = try XCTUnwrap(hexDecode(identity.pubUncompressed, expectedBytes: 65))
    XCTAssertEqual(privKey.publicKey.x963Representation, pubBytes)
    return P256AlertDecryptor(
      recipientPublicKeyUncompressed: pubBytes,
      ecdh: { ephPubBytes in
        onECDH?()
        let ephPub = try P256.KeyAgreement.PublicKey(x963Representation: ephPubBytes)
        let shared = try privKey.sharedSecretFromKeyAgreement(with: ephPub)
        return shared.withUnsafeBytes { Data($0) }
      }
    )
  }

  // MARK: - OpenSSH P-256 Public Key & Fingerprint Encoding

  func testFormatOpenSSHP256PublicKeyMatchesGoldenVectors() throws {
    let vectors = try loadP256Vectors()
    for identity in [vectors.identities.recipientP256, vectors.identities.otherRecipientP256] {
      let pub65 = try XCTUnwrap(hexDecode(identity.pubUncompressed, expectedBytes: 65))
      let formatted = try HardwareKeyStore.formatOpenSSHP256PublicKey(uncompressedPub65: pub65)
      XCTAssertEqual(formatted.publicKeyOpenSSH, identity.sshPub)
      XCTAssertEqual(formatted.fingerprintSha256, identity.fingerprint)
    }
  }

  func testFormatOpenSSHP256PublicKeyRejectsInvalidPoints() {
    // Wrong length (compressed 33 bytes).
    XCTAssertThrowsError(
      try HardwareKeyStore.formatOpenSSHP256PublicKey(uncompressedPub65: Data([0x02] + [UInt8](repeating: 1, count: 32)))
    )
    // Wrong prefix byte.
    XCTAssertThrowsError(
      try HardwareKeyStore.formatOpenSSHP256PublicKey(uncompressedPub65: Data([0x03] + [UInt8](repeating: 1, count: 64)))
    )
    // Off-curve point (0x04 || 0..0).
    XCTAssertThrowsError(
      try HardwareKeyStore.formatOpenSSHP256PublicKey(uncompressedPub65: Data([0x04] + [UInt8](repeating: 0, count: 64)))
    )
  }

  // MARK: - ECDSA P-256 DER Canonicalization & Raw r||s Conversion

  func testECDSASignatureDERCanonicalizationAndRawRSRoundTrip() throws {
    // 1. Real CryptoKit signatures verify after DER canonicalization and DER <-> raw r||s round-trip.
    let key = P256.Signing.PrivateKey()
    let message = Data("tunn-hardware-key-sign-test".utf8)
    for _ in 0..<8 {
      let sig = try key.signature(for: message)
      let der = sig.derRepresentation
      let canonical = try HardwareKeyStore.canonicalizeECDSAP256SignatureDER(der)
      XCTAssertEqual(canonical, der)

      let rawRS = try HardwareKeyStore.derSignatureToRawRS(canonical)
      XCTAssertEqual(rawRS.count, 64)
      XCTAssertEqual(rawRS, sig.rawRepresentation)

      let backToDER = try HardwareKeyStore.rawRSToDERSignature(rawRS)
      XCTAssertEqual(backToDER, canonical)

      let parsedSig = try P256.Signing.ECDSASignature(derRepresentation: backToDER)
      XCTAssertTrue(key.publicKey.isValidSignature(parsedSig, for: message))
    }

    // 2. High-bit (0x80+) r and leading-zero s edge case.
    var highBitR = [UInt8](repeating: 0x11, count: 32)
    highBitR[0] = 0x8F
    var leadingZeroS = [UInt8](repeating: 0x22, count: 32)
    leadingZeroS[0] = 0x00
    leadingZeroS[1] = 0x00
    leadingZeroS[2] = 0x7A

    let derEdge = try HardwareKeyStore.encodeECDSAP256SignatureDER(
      r: Data(highBitR),
      s: Data(leadingZeroS)
    )
    // r must have 0x00 prefix (33 bytes), s must strip the 2 leading zeros (30 bytes).
    let (parsedR, parsedS) = try HardwareKeyStore.parseECDSAP256SignatureDER(derEdge)
    XCTAssertEqual(parsedR, Data(highBitR))
    XCTAssertEqual(parsedS, Data(leadingZeroS))
    XCTAssertEqual(try HardwareKeyStore.derSignatureToRawRS(derEdge), Data(highBitR + leadingZeroS))
    XCTAssertEqual(try HardwareKeyStore.rawRSToDERSignature(Data(highBitR + leadingZeroS)), derEdge)
  }

  func testECDSASignatureDERRejectsMalformedAndOutOfRangeInputs() {
    // Empty & truncated.
    XCTAssertThrowsError(try HardwareKeyStore.parseECDSAP256SignatureDER(Data()))
    XCTAssertThrowsError(try HardwareKeyStore.parseECDSAP256SignatureDER(Data([0x30, 0x06, 0x02, 0x01, 0x01])))
    // Trailing garbage byte.
    XCTAssertThrowsError(try HardwareKeyStore.parseECDSAP256SignatureDER(Data([0x30, 0x06, 0x02, 0x01, 0x01, 0x02, 0x01, 0x01, 0xFF])))
    // Negative integer (high bit set without 0x00 prefix).
    XCTAssertThrowsError(try HardwareKeyStore.parseECDSAP256SignatureDER(Data([0x30, 0x06, 0x02, 0x01, 0x80, 0x02, 0x01, 0x01])))
    // Non-canonical leading zero (next byte < 0x80).
    XCTAssertThrowsError(try HardwareKeyStore.parseECDSAP256SignatureDER(Data([0x30, 0x07, 0x02, 0x02, 0x00, 0x7F, 0x02, 0x01, 0x01])))
    // Zero r.
    XCTAssertThrowsError(try HardwareKeyStore.parseECDSAP256SignatureDER(Data([0x30, 0x06, 0x02, 0x01, 0x00, 0x02, 0x01, 0x01])))
    // r == N (curve order).
    let orderData = Data(HardwareKeyStore.p256GroupOrderBytes)
    let oneData = Data([UInt8](repeating: 0, count: 31) + [1])
    XCTAssertThrowsError(try HardwareKeyStore.encodeECDSAP256SignatureDER(r: orderData, s: oneData))
    XCTAssertThrowsError(try HardwareKeyStore.encodeECDSAP256SignatureDER(r: oneData, s: orderData))
    // Wrong raw r||s length.
    XCTAssertThrowsError(try HardwareKeyStore.rawRSToDERSignature(Data(repeating: 1, count: 63)))
  }

  // MARK: - Key ID Validation & Fail-Closed Entitlements

  func testKeyIdValidation() throws {
    XCTAssertThrowsError(try HardwareKeyStore.applicationTag(for: ""))
    XCTAssertThrowsError(try HardwareKeyStore.applicationTag(for: "bad\0id"))
    XCTAssertThrowsError(try HardwareKeyStore.applicationTag(for: String(repeating: "a", count: 257)))
    let tag = try HardwareKeyStore.applicationTag(for: "room-key-1")
    XCTAssertEqual(String(data: tag, encoding: .utf8), "sh.tunn.hwkey.room-key-1")
  }

  func testUnresolvedSharedKeychainAccessGroupFailsClosed() {
    TunnSharedKeychain.accessGroupResolver = { nil }
    XCTAssertFalse(HardwareKeyStore.isHardwareKeySupported())

    XCTAssertThrowsError(try HardwareKeyStore.getHardwarePublicKey(keyId: "k1")) { err in
      XCTAssertEqual(err as? HardwareKeyStoreError, .missingEntitlement)
    }
    XCTAssertThrowsError(try HardwareKeyStore.deleteHardwareKey(keyId: "k1")) { err in
      XCTAssertEqual(err as? HardwareKeyStoreError, .missingEntitlement)
    }
    XCTAssertThrowsError(try HardwareKeyStore.signHardwareKey(keyId: "k1", payload: Data("hi".utf8))) { err in
      XCTAssertEqual(err as? HardwareKeyStoreError, .missingEntitlement)
    }
  }

  // MARK: - libtunn C Callback Trampolines

  func testLibtunnHardwareCallbackTrampolinesSignAndECDH() throws {
    let vectors = try loadP256Vectors()
    let signKey = P256.Signing.PrivateKey()
    let ecdhPrivBytes = try XCTUnwrap(hexDecode(vectors.identities.recipientP256.privScalar, expectedBytes: 32))
    let ecdhPrivKey = try P256.KeyAgreement.PrivateKey(rawRepresentation: ecdhPrivBytes)

    var signedKeyIDs: [String] = []
    TunnHardwareLibtunnCallbacks.signHandler = { keyId, payload in
      signedKeyIDs.append(keyId)
      return try signKey.signature(for: payload).derRepresentation
    }
    TunnHardwareLibtunnCallbacks.ecdhHandler = { _, peerPub in
      let peer = try P256.KeyAgreement.PublicKey(x963Representation: peerPub)
      return try ecdhPrivKey.sharedSecretFromKeyAgreement(with: peer).withUnsafeBytes { Data($0) }
    }

    // 1. Sign non-empty payload via C trampoline.
    let payload = Data("ssh-userauth-challenge".utf8)
    var outSig = [UInt8](repeating: 0, count: 128)
    var outSigLen: size_t = 0
    let signRC: Int32 = "hw-key-42".withCString { cKey in
      payload.withUnsafeBytes { pBuf in
        outSig.withUnsafeMutableBufferPointer { oBuf in
          TunnHardwareLibtunnCallbacks.signTrampoline(
            cKey,
            pBuf.bindMemory(to: UInt8.self).baseAddress,
            size_t(payload.count),
            oBuf.baseAddress,
            size_t(oBuf.count),
            &outSigLen
          )
        }
      }
    }
    XCTAssertEqual(signRC, 0)
    XCTAssertGreaterThan(outSigLen, 0)
    XCTAssertEqual(signedKeyIDs, ["hw-key-42"])
    let producedSig = try P256.Signing.ECDSASignature(derRepresentation: Data(outSig.prefix(Int(outSigLen))))
    XCTAssertTrue(signKey.publicKey.isValidSignature(producedSig, for: payload))

    // 2. Empty payload with NULL pointer is valid per T-124 ABI.
    outSigLen = 0
    let emptyRC: Int32 = "hw-key-42".withCString { cKey in
      outSig.withUnsafeMutableBufferPointer { oBuf in
        TunnHardwareLibtunnCallbacks.signTrampoline(
          cKey,
          nil,
          0,
          oBuf.baseAddress,
          size_t(oBuf.count),
          &outSigLen
        )
      }
    }
    XCTAssertEqual(emptyRC, 0)
    XCTAssertGreaterThan(outSigLen, 0)

    // 3. Undersized output buffer fails closed.
    var tinyBuf = [UInt8](repeating: 0, count: 8)
    outSigLen = 99
    let smallRC: Int32 = "hw-key-42".withCString { cKey in
      tinyBuf.withUnsafeMutableBufferPointer { oBuf in
        TunnHardwareLibtunnCallbacks.signTrampoline(
          cKey,
          nil,
          0,
          oBuf.baseAddress,
          size_t(oBuf.count),
          &outSigLen
        )
      }
    }
    XCTAssertNotEqual(smallRC, 0)
    XCTAssertEqual(outSigLen, 0)

    // 4. ECDH trampoline matches T-123 golden vector shared secret byte-for-byte.
    let v = vectors.dekWrapP256[0]
    let ephPub = try XCTUnwrap(hexDecode(v.ephPubUncompressed, expectedBytes: 65))
    let expectedSecret = try XCTUnwrap(hexDecode(v.sharedSecret, expectedBytes: 32))
    var outSecret = [UInt8](repeating: 0, count: 32)
    var outSecretLen: size_t = 0
    let ecdhRC: Int32 = "hw-key-42".withCString { cKey in
      ephPub.withUnsafeBytes { pBuf in
        outSecret.withUnsafeMutableBufferPointer { oBuf in
          TunnHardwareLibtunnCallbacks.ecdhTrampoline(
            cKey,
            pBuf.bindMemory(to: UInt8.self).baseAddress,
            size_t(ephPub.count),
            oBuf.baseAddress,
            size_t(oBuf.count),
            &outSecretLen
          )
        }
      }
    }
    XCTAssertEqual(ecdhRC, 0)
    XCTAssertEqual(outSecretLen, 32)
    XCTAssertEqual(Data(outSecret), expectedSecret)

    // 5. Invalid peer pub length fails closed.
    outSecretLen = 99
    let badPeerRC: Int32 = "hw-key-42".withCString { cKey in
      ephPub.withUnsafeBytes { pBuf in
        outSecret.withUnsafeMutableBufferPointer { oBuf in
          TunnHardwareLibtunnCallbacks.ecdhTrampoline(
            cKey,
            pBuf.bindMemory(to: UInt8.self).baseAddress,
            32,
            oBuf.baseAddress,
            size_t(oBuf.count),
            &outSecretLen
          )
        }
      }
    }
    XCTAssertNotEqual(badPeerRC, 0)
    XCTAssertEqual(outSecretLen, 0)
  }

  // MARK: - SharedPushKeychain JSON Schema

  func testSharedPushKeychainBackwardCompatibilityAndHardwareKeyID() throws {
    // Legacy JSON without hw_key_id still decodes cleanly.
    let legacyJSON = Data("{\"x25519_priv\":\"0011\",\"room_id\":\"room-1\",\"nodes\":{\"a\":\"bb\"}}".utf8)
    let legacy = try XCTUnwrap(SharedPushKeychain.decode(from: legacyJSON))
    XCTAssertEqual(legacy.x25519Priv, "0011")
    XCTAssertEqual(legacy.roomID, "room-1")
    XCTAssertNil(legacy.hwKeyID)

    // Hardware-only JSON without x25519_priv decodes and round-trips cleanly.
    let hwJSON = Data("{\"hw_key_id\":\"se-key-1\",\"room_id\":\"room-1\",\"nodes\":{\"a\":\"bb\"}}".utf8)
    let hw = try XCTUnwrap(SharedPushKeychain.decode(from: hwJSON))
    XCTAssertEqual(hw.x25519Priv, "")
    XCTAssertEqual(hw.hwKeyID, "se-key-1")
    let reencoded = try XCTUnwrap(hw.encode())
    XCTAssertEqual(SharedPushKeychain.decode(from: reencoded), hw)

    // Missing both x25519_priv and hw_key_id fails closed.
    let emptyJSON = Data("{\"room_id\":\"room-1\",\"nodes\":{\"a\":\"bb\"}}".utf8)
    XCTAssertNil(SharedPushKeychain.decode(from: emptyJSON))
  }

  // MARK: - T-123 P-256 DEK Unwrap & Alert Envelope Golden Vectors

  func testUnwrapDEKP256MatchesT123GoldenVectors() throws {
    let vectors = try loadP256Vectors()
    let decryptor = try makeSoftwareP256Decryptor(from: vectors.identities.recipientP256)

    for v in vectors.dekWrapP256 {
      let wrapped = try XCTUnwrap(Data(base64Encoded: v.wrappedDekB64), v.name)
      XCTAssertEqual(wrapped, hexDecode(v.wrappedDekHex, expectedBytes: 125), v.name)

      let expectedDEK = try XCTUnwrap(hexDecode(v.dek, expectedBytes: 32), v.name)
      let unwrapped = try XCTUnwrap(
        unwrapDEKP256(
          wrapped: wrapped,
          recipientPublicKeyUncompressed: decryptor.recipientPublicKeyUncompressed,
          ecdh: decryptor.ecdh
        ),
        "unwrapDEKP256 failed for vector \(v.name)"
      )
      let unwrappedBytes = unwrapped.withUnsafeBytes { Data($0) }
      XCTAssertEqual(unwrappedBytes, expectedDEK, v.name)
    }
  }

  func testOpenAlertP256AndMixedRoomGoldenVectors() throws {
    let vectors = try loadP256Vectors()
    let p256Decryptor = try makeSoftwareP256Decryptor(from: vectors.identities.recipientP256)

    for v in vectors.alertEnvelope.valid {
      let hwKeychain = SharedPushKeychain(
        roomID: v.roomId,
        nodes: [v.nodeName: vectors.identities.host.ed25519Pub],
        hwKeyID: "se-key-test"
      )

      // 1. Multi-key envelope (`keys` map).
      let multiEnv = PushAlertEnvelope(
        room: v.roomId,
        node: v.nodeName,
        id: v.id,
        ct: v.ct,
        sig: v.sig,
        keys: v.keys
      )
      let multiPres = try XCTUnwrap(
        openAlert(
          envelope: multiEnv,
          keychain: hwKeychain,
          p256DecryptorProvider: { keyID in
            XCTAssertEqual(keyID, "se-key-test")
            return p256Decryptor
          }
        ),
        "P-256 openAlert failed for valid multi-key vector \(v.name)"
      )
      XCTAssertEqual(multiPres.agent, v.expectedAgent.pushAlertAgent, v.name)
      XCTAssertEqual(multiPres.snippet, v.expectedSnippet, v.name)

      // 2. APNs single-key trimmed envelope (`v: 1`, singular `key`).
      let p256Wrapped = try XCTUnwrap(v.keys[vectors.identities.recipientP256.fingerprint], v.name)
      let singleEnv = PushAlertEnvelope(
        v: 1,
        room: v.roomId,
        node: v.nodeName,
        id: v.id,
        ct: v.ct,
        sig: v.sig,
        key: p256Wrapped
      )
      let singlePres = try XCTUnwrap(
        openAlert(
          envelope: singleEnv,
          keychain: hwKeychain,
          p256DecryptorProvider: { _ in p256Decryptor }
        ),
        "P-256 openAlert failed for valid single-key vector \(v.name)"
      )
      XCTAssertEqual(singlePres, multiPres, v.name)

      // 3. Mixed room vector must ALSO still decrypt via legacy 92-byte X25519 keychain.
      if v.keys[vectors.identities.recipientEd25519.fingerprint] != nil {
        let edKeychain = SharedPushKeychain(
          x25519Priv: vectors.identities.recipientEd25519.x25519PrivUnclamped,
          roomID: v.roomId,
          nodes: [v.nodeName: vectors.identities.host.ed25519Pub]
        )
        let edPres = try XCTUnwrap(
          openAlert(envelope: multiEnv, keychain: edKeychain),
          "Legacy X25519 openAlert regressed on mixed vector \(v.name)"
        )
        XCTAssertEqual(edPres, multiPres, v.name)
      }
    }
  }

  func testOpenAlertP256InvalidVectorsFailClosedAndSkipHardwareECDHBeforeVerify() throws {
    let vectors = try loadP256Vectors()
    let expectedRoom = vectors.alertEnvelope.valid[0].roomId
    let expectedNode = vectors.alertEnvelope.valid[0].nodeName
    let hwKeychain = SharedPushKeychain(
      roomID: expectedRoom,
      nodes: [expectedNode: vectors.identities.host.ed25519Pub],
      hwKeyID: "se-key-test"
    )

    let mustNotInvokeECDH: Set<String> = [
      "tampered_ct",
      "tampered_sig",
      "off_curve_ephemeral_point",
      "wrong_room",
      "empty_keys",
    ]

    for v in vectors.alertEnvelope.invalid {
      var ecdhCalls = 0
      let decryptor = try makeSoftwareP256Decryptor(
        from: vectors.identities.recipientP256,
        onECDH: { ecdhCalls += 1 }
      )
      let env = PushAlertEnvelope(
        room: v.roomId,
        node: v.nodeName,
        id: v.id,
        ct: v.ct,
        sig: v.sig,
        keys: v.keys
      )
      let pres = openAlert(
        envelope: env,
        keychain: hwKeychain,
        p256DecryptorProvider: { _ in decryptor }
      )
      XCTAssertNil(pres, "Invalid P-256 vector \(v.name) (\(v.reason)) must fail closed")
      if mustNotInvokeECDH.contains(v.name) {
        XCTAssertEqual(
          ecdhCalls,
          0,
          "Invalid P-256 vector \(v.name) must not invoke hardware ECDH"
        )
      }
    }
  }
}
